#!/usr/bin/env bash
# Model-checks Leases.tla: the code as it stands, then variants with one
# guard removed, each of which must be caught. Exits 0 only when every
# result is the expected one and the covered code still matches the
# digest SKILL.md records. KEEP_DIR, when set, keeps TLC's output there.
#
# check.sh --drift does only the digest comparison, which needs no Java and
# no TLC. hk and CI run it so a change to covered code cannot go unnoticed.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
drift_only=0
case "${1:-}" in
  "") ;;
  --drift) drift_only=1 ;;
  *)
    echo "usage: check.sh [--drift]" >&2
    exit 2
    ;;
esac
if [ "$#" -gt 1 ]; then
  echo "usage: check.sh [--drift]" >&2
  exit 2
fi
failed=0
# KEEP_DIR, made absolute now, relative to where the script was run.
keep=
if [ "$drift_only" = 0 ] && [ -n "${KEEP_DIR:-}" ]; then
  mkdir -p "$KEEP_DIR"
  keep=$(cd "$KEEP_DIR" && pwd)
fi

# The covered files, one path per line, in a file hk reads as well. Read
# with a loop, as macOS's bash 3.2 has no mapfile.
if [ ! -r "$here/covered" ]; then
  echo "FAIL  $here/covered is missing, so the covered code cannot be checked." >&2
  exit 1
fi
covered=()
while IFS= read -r path || [ -n "$path" ]; do
  [ -n "$path" ] && covered+=("$path")
done <"$here/covered"
if [ "${#covered[@]}" -eq 0 ]; then
  echo "FAIL  $here/covered lists no files, so the covered code cannot be checked." >&2
  exit 1
fi

root=$(git -C "$here" rev-parse --show-toplevel)
# A covered file that was renamed or deleted is drift as much as an edit is.
missing=()
for path in "${covered[@]}"; do
  [ -f "$root/$path" ] || missing+=("$path")
done
if [ "${#missing[@]}" -gt 0 ]; then
  echo "DRIFT covered code was renamed or deleted since the lease model was last checked against it:"
  printf '        %s\n' "${missing[@]}"
  echo "      Use the lease-fencing skill (.claude/skills/lease-fencing/SKILL.md), \"When you change the code\","
  echo "      and update $here/covered to the files that now hold that code."
  exit 1
fi
# A digest of the files rather than a commit, which a squash merge discards.
digest=$(cd "$root" && cat "${covered[@]}" | git hash-object --stdin)
if grep -q "^Last in sync: .*\`$digest\`" "$here/SKILL.md"; then
  echo "ok    in sync"
else
  echo "DRIFT covered code changed since the lease model was last checked against it."
  echo "      Use the lease-fencing skill (.claude/skills/lease-fencing/SKILL.md), \"When you change the code\"."
  echo "      Do not just paste in the new digest, $digest: that is its step 5, after the model matches the code."
  failed=1
fi
if [ "$drift_only" = 1 ]; then
  exit "$failed"
fi

# Java and TLC are pinned in mise.toml and mise.lock, like every other tool.
cd "$root"
# Installs only what is missing, so a run leaves mise.lock alone.
if ! mise which java >/dev/null 2>&1 || ! mise where http:tla2tools >/dev/null 2>&1; then
  mise install --quiet java http:tla2tools >&2
fi
java=$(mise which java)
jar=$(mise where http:tla2tools)/tla2tools.jar

if [ -n "$keep" ]; then
  out=$keep
else
  out=$(mktemp -d)
  trap 'rm -rf "${out:?}"' EXIT
fi
cp "$here/Leases.tla" "$out/"
cd "$out"

# check NAME VARIANT TXS EXPECT INVARIANT...
# EXPECT is "holds", or the invariant TLC must report broken.
check() {
  local name=$1 variant=$2 txs=$3 expect=$4
  shift 4
  {
    echo "SPECIFICATION Spec"
    echo "SYMMETRY Symmetry"
    echo "CHECK_DEADLOCK FALSE"
    echo "CONSTANTS None = None Txs = {$txs} MaxTime = 4 TTL = 2 MaxLeases = 3"
    echo "CONSTANTS Variant = \"$variant\""
    printf 'INVARIANT %s\n' "$@"
  } >"$name.cfg"
  "$java" -XX:+UseParallelGC -cp "$jar" tlc2.TLC -workers auto -metadir "$out/states-$name" \
    -config "$name.cfg" Leases.tla >"$name.out" 2>&1 || true

  local got
  if grep -q 'No error has been found' "$name.out"; then
    got=holds
  else
    got=$(sed -n 's/^Error: Invariant \(.*\) is violated.*/\1/p' "$name.out" | head -1)
  fi
  if [ "$got" = "$expect" ]; then
    printf 'ok    %-16s %s\n' "$name" "$got"
  else
    printf 'FAIL  %-16s expected %s, got %s\n' "$name" "$expect" "${got:-a TLC error}"
    tail -80 "$name.out"
    failed=1
  fi
}

safe=(OneLeasePerNode NoWriteAfterReclaim)
check code             code             "t1, t2, t3" holds               "${safe[@]}"
check known-finding    code             "t1, t2"     ExpiryIsFinal       ExpiryIsFinal
check no-recheck       no-recheck       "t1, t2"     OneLeasePerNode     "${safe[@]}"
check no-node-lock     no-node-lock     "t1, t2"     OneLeasePerNode     "${safe[@]}"
check no-lease-fence   no-lease-fence   "t1, t2"     NoWriteAfterReclaim "${safe[@]}"
check clock-timestamp  clock-timestamp  "t1, t2"     OneLeasePerNode     "${safe[@]}"
check release-expired  release-expired  "t1, t2, t3" holds               "${safe[@]}" ExpiryIsFinal
exit "$failed"
