#!/bin/sh
# Rule tests, plus the 30-day simulation as ten separate processes (SQLite in one process contends).
cd "$(dirname "$0")/.." || exit 1
out=$(mktemp -d); trap 'rm -rf "$out"' EXIT
go test -c -o "$out/sim" ./internal/engine || exit 1
(go test -count=1 ./internal/spec ./internal/store >"$out/spec.log" 2>&1; echo $? >"$out/spec.rc") &
cd internal/engine || exit 1
("$out/sim" -test.v -test.skip ThirtyDays >"$out/rules.log" 2>&1; echo $? >"$out/rules.rc") &
for g in 0 1 2 3 4 5 6 7 8 9; do
  ("$out/sim" -test.v -test.run "ThirtyDays/group$g\$" >"$out/g$g.log" 2>&1; echo $? >"$out/g$g.rc") &
done
wait
grep -hE 'slots=|restarts=|^(--- |ok|FAIL|panic)' "$out"/*.log
for f in "$out"/*.rc; do [ "$(cat "$f")" = 0 ] || { cat "${f%.rc}.log"; bad=1; }; done
[ -z "${bad:-}" ]
