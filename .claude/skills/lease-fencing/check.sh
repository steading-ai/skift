#!/usr/bin/env bash
# Model-checks Leases.tla: the code as it stands, then variants with one
# guard removed, each of which must be caught. Exits 0 only when every
# result is the expected one and the covered code still matches the
# digest SKILL.md records. KEEP_DIR, when set, keeps TLC's output there.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
covered=(
  internal/domain/lease.go
  internal/domain/claim_node.go
  internal/domain/patch.go
  internal/store/store.go
  internal/store/ready.go
  internal/store/queries/leases.sql
  internal/store/queries/nodes.sql
  internal/store/migrations/00006_leases.sql
)
failed=0

root=$(git -C "$here" rev-parse --show-toplevel)
# A digest of the files rather than a commit, which a squash merge discards.
digest=$(cd "$root" && cat "${covered[@]}" | git hash-object --stdin)
if grep -q "^Last in sync: .*\`$digest\`" "$here/SKILL.md"; then
  echo "ok    in sync"
else
  echo "DRIFT covered code has changed, so the results below may not describe it."
  echo "      Its digest is now $digest. SKILL.md says what to do."
  failed=1
fi

java_tool="java@temurin-25"
tlc_tool="http:tla2tools[url=https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar,checksum=sha256:936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88]@1.7.4"

# From / so the tools stay out of the repository's mise.toml and mise.lock.
cd /
mise install "$java_tool" "$tlc_tool" >&2
java=$(mise which java --tool "$java_tool")
jar=$(mise where "$tlc_tool")/tla2tools.jar

if [ -n "${KEEP_DIR:-}" ]; then
  out=$KEEP_DIR
  mkdir -p "$out"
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
