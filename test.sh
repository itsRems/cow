#!/bin/sh
# The tests, in two halves at once: each half makes its own scratch repo in $TMPDIR, which
# has to be on a disk that shares blocks between files (or set COW_TEST_FULL_COPIES=1).
set -e
cd "$(dirname "$0")"
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
go vet .
go test -c -o "$bin/t" .
half='^Test(Golden|New|Rerun|Rm|Prune|RefreshMoves|Sizes|Spares|Pack|Old|Step|Shared)'
"$bin/t" -test.run "$half" >"$bin/a" 2>&1 & a=$!
"$bin/t" -test.skip "$half" >"$bin/b" 2>&1 & b=$!
ok=0
wait $a || ok=1
wait $b || ok=1
grep -hv '^cow:' "$bin/a" "$bin/b" || true
exit $ok
