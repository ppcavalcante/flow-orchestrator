#!/usr/bin/env bash
# race_shard.sh <index> <count> — run shard <index> (0-based) of <count> of the -race suite.
#
# pkg/workflow's -race run outgrew CI's 30m ceiling (2026-12). A fixed ceiling sized against
# a measurement expires as the suite grows, so the package's top-level tests are split by a
# deterministic round-robin over `go test -list`, and the shards are recomputed from the
# list on every run: a new test lands in some shard with no edit here. Shard 0 also runs
# every other package. RACE_SHARD_CHECK=1 only verifies the partition (each test in exactly
# one shard) and runs nothing.
set -euo pipefail

idx=${1:?shard index}
count=${2:?shard count}
pkg=./pkg/workflow
timeout=${RACE_SHARD_TIMEOUT:-30m}

tests=()
while IFS= read -r name; do tests+=("$name"); done < <(go test -list '.*' "$pkg" | grep -E '^(Test|Example|Fuzz)[A-Za-z0-9_]*$' | LC_ALL=C sort)
if [ "${#tests[@]}" -eq 0 ]; then
  echo "race_shard: no tests listed for $pkg" >&2
  exit 1
fi

shard_of() { # round-robin over the sorted list
  local i
  for i in "${!tests[@]}"; do
    if [ $((i % count)) -eq "$1" ]; then printf '%s\n' "${tests[$i]}"; fi
  done
}

if [ "${RACE_SHARD_CHECK:-0}" = 1 ]; then
  union=$(for s in $(seq 0 $((count - 1))); do shard_of "$s"; done | LC_ALL=C sort)
  if [ "$union" != "$(printf '%s\n' "${tests[@]}")" ]; then
    echo "race_shard: shards do not partition the test list" >&2
    exit 1
  fi
  echo "race_shard: ${#tests[@]} tests partition into $count shards"
  exit 0
fi

mine=$(shard_of "$idx" | paste -sd '|' -)
echo "race_shard: shard $idx/$count runs $(shard_of "$idx" | wc -l | tr -d ' ') of ${#tests[@]} $pkg tests"
rc=0
go test -race -count=1 -timeout "$timeout" -run "^(${mine})\$" "$pkg" || rc=$?
if [ "$idx" -eq 0 ]; then
  # shellcheck disable=SC2046 # word-splitting the package list is intended
  go test -race -count=1 -timeout "$timeout" $(go list ./... | grep -v '/pkg/workflow$') || rc=$?
fi
exit "$rc"
