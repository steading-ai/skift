#!/usr/bin/env bash
# Model-checks every model under formal/, or the ones named, with TLC. Each
# model is a directory holding one .tla module and the files formal/README.md
# describes. Exits 0 only when every check gives its expected result, and the
# code each model covers still matches the digest its README records.
#
# check.sh --drift [model...] only compares digests and the guard, which needs
# no Java and no TLC. hk runs it, so a change to covered code cannot go
# unnoticed. KEEP_DIR, when set, keeps TLC's output there, a directory per model.
set -euo pipefail

usage() {
  echo "usage: formal/check.sh [--drift] [model...]" >&2
  exit 2
}

formal=$(cd "$(dirname "$0")" && pwd)
root=$(git -C "$formal" rev-parse --show-toplevel)
drift_only=0
if [ "${1:-}" = --drift ]; then
  drift_only=1
  shift
fi
models=()
for arg in "$@"; do
  case "$arg" in
    -*) usage ;;
  esac
  [ -r "$formal/$arg/checks" ] || {
    echo "FAIL  formal/$arg is not a model: it has no checks file." >&2
    exit 2
  }
  models+=("$arg")
done
if [ "${#models[@]}" -eq 0 ]; then
  for dir in "$formal"/*/; do
    [ -r "$dir/checks" ] && models+=("$(basename "$dir")")
  done
fi
# KEEP_DIR, made absolute now, relative to where the script was run.
keep=
if [ "$drift_only" = 0 ] && [ -n "${KEEP_DIR:-}" ]; then
  mkdir -p "$KEEP_DIR"
  keep=$(cd "$KEEP_DIR" && pwd)
fi
failed=0

# trim prints its argument without leading or trailing spaces.
trim() {
  local s=$1
  s=${s#"${s%%[![:space:]]*}"}
  printf '%s' "${s%"${s##*[![:space:]]}"}"
}

# drift MODEL prints whether the code MODEL covers matches the digest its
# README records, and whether code the guard finds is covered. Returns 1 on
# drift. Lists are read with loops, as macOS's bash 3.2 has no mapfile.
drift() {
  local model=$1 dir=$formal/$1 path guide
  guide="Follow formal/README.md, \"When the covered code changes\", for formal/$model."
  local covered=()
  if [ -r "$dir/covered" ]; then
    while IFS= read -r path || [ -n "$path" ]; do
      [ -n "$path" ] && covered+=("$path")
    done <"$dir/covered"
  fi
  if [ "${#covered[@]}" -eq 0 ]; then
    echo "FAIL  formal/$model/covered lists no files, so the covered code cannot be checked."
    return 1
  fi

  # A covered file that was renamed or deleted is drift as much as an edit is.
  local missing=()
  for path in "${covered[@]}"; do
    [ -f "$root/$path" ] || missing+=("$path")
  done
  if [ "${#missing[@]}" -gt 0 ]; then
    echo "DRIFT formal/$model: covered code was renamed or deleted since the model was last checked against it:"
    printf '        %s\n' "${missing[@]}"
    echo "      $guide"
    echo "      Then list the files that now hold that code in formal/$model/covered."
    return 1
  fi

  # The guard: each line is a pathspec and a pattern, and a file the pattern
  # matches holds code the model describes, so it has to be covered.
  local status=0 line spec pattern file
  if [ -r "$dir/guard" ]; then
    while IFS= read -r line || [ -n "$line" ]; do
      case "$line" in "" | "#"*) continue ;; esac
      spec=${line%% *}
      pattern=$(trim "${line#* }")
      while IFS= read -r file; do
        [ -n "$file" ] || continue
        case " ${covered[*]} " in
          *" $file "*) ;;
          *)
            echo "DRIFT formal/$model: $file matches the guard ($pattern) but is not covered."
            echo "      $guide"
            echo "      Then add it to formal/$model/covered."
            status=1
            ;;
        esac
      done < <(git -C "$root" grep --untracked -lE "$pattern" -- "$spec" ':!*_test.go' ':!*.gen.go' || true)
    done <"$dir/guard"
  fi

  # A digest of the files rather than a commit, which a squash merge discards.
  local digest
  digest=$(cd "$root" && cat "${covered[@]}" | git hash-object --stdin)
  if grep -q "^Last in sync: .*\`$digest\`" "$dir/README.md"; then
    [ "$status" = 0 ] && echo "ok    $model in sync"
  else
    echo "DRIFT formal/$model: covered code changed since the model was last checked against it."
    echo "      $guide"
    echo "      Do not just paste in the new digest, $digest: that is the last step, after the model matches the code."
    status=1
  fi
  return "$status"
}

for model in "${models[@]}"; do
  drift "$model" || failed=1
done
if [ "$drift_only" = 1 ]; then
  exit "$failed"
fi

# Java and TLC are pinned in mise.toml and mise.lock, like every other tool.
# Installs only what is missing, so a run leaves mise.lock alone.
cd "$root"
if ! mise which java >/dev/null 2>&1 || ! mise where http:tla2tools >/dev/null 2>&1; then
  mise install --quiet java http:tla2tools >&2
fi
java=$(mise which java)
jar=$(mise where http:tla2tools)/tla2tools.jar

if [ -n "$keep" ]; then
  work=$keep
else
  work=$(mktemp -d)
  trap 'rm -rf "${work:?}"' EXIT
fi

# check MODEL NAME EXPECT STATES CONSTANTS INVARIANTS runs one row of a
# model's checks table. EXPECT is "holds", or the invariant TLC must report
# broken. STATES is the distinct-state count a passing run must reach, or "-".
check() {
  local model=$1 name=$2 expect=$3 states=$4 constants=$5 invariants=$6
  local out=$work/$model module
  module=$(cd "$formal/$model" && ls -- *.tla)
  mkdir -p "$out"
  cp "$formal/$model/$module" "$out/"
  {
    cat "$formal/$model/base.cfg"
    echo "CONSTANTS $constants"
    printf 'INVARIANT %s\n' $invariants
  } >"$out/$name.cfg"
  (cd "$out" && "$java" -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers auto -metadir "$out/states-$name" \
    -config "$name.cfg" "$module" >"$name.out" 2>&1) || true

  local got found
  if grep -q 'No error has been found' "$out/$name.out"; then
    got=holds
  else
    got=$(sed -n 's/^Error: Invariant \(.*\) is violated.*/\1/p' "$out/$name.out" | head -1)
  fi
  found=$(sed -n 's/^[0-9]* states generated, \([0-9]*\) distinct states found.*/\1/p' "$out/$name.out" | tail -1)
  if [ "$got" != "$expect" ]; then
    printf 'FAIL  %-8s %-16s expected %s, got %s\n' "$model" "$name" "$expect" "${got:-a TLC error}"
    tail -80 "$out/$name.out"
    failed=1
  elif [ "$states" != - ] && [ "$found" != "$states" ]; then
    # A pass over far fewer states can mean a change made the model vacuous.
    printf 'FAIL  %-8s %-16s %s, but over %s distinct states, not %s\n' "$model" "$name" "$got" "${found:-?}" "$states"
    echo "      If the model changed on purpose and you have read why, put $found in formal/$model/checks."
    failed=1
  else
    printf 'ok    %-8s %-16s %s\n' "$model" "$name" "$got"
  fi
}

for model in "${models[@]}"; do
  while IFS='|' read -r name expect states constants invariants || [ -n "$name" ]; do
    name=$(trim "$name")
    case "$name" in "" | "#"*) continue ;; esac
    check "$model" "$name" "$(trim "$expect")" "$(trim "$states")" "$(trim "$constants")" "$(trim "$invariants")"
  done <"$formal/$model/checks"
done
exit "$failed"
