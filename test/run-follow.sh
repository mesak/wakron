#!/bin/sh
# examples/follow-results.sh against a stand-in for wakron with three finished runs.
cd "$(dirname "$0")/.." || exit 1
W=$(mktemp -d); trap 'rm -rf "$W"' EXIT; bad=0
check() { if [ "$2" = 0 ]; then echo "ok: $1"; else echo "FAIL: $1"; cat "$W/err"; bad=1; fi; }
cat >"$W/wakron" <<'F'
#!/bin/sh
[ -z "$SAY" ] || { echo "$SAY" >&2; exit "$END"; }
n=; for a; do case $a in after=*) n=${a#after=} ;; esac; done
[ -n "$n" ] || { echo '{"runs":[],"next":3}'; exit; }
[ "$n" -ge 3 ] && echo "{\"runs\":[],\"next\":$n}" || echo "{\"runs\":[{\"run_id\":\"r$((n + 1))\"}],\"next\":$((n + 1)),\"missed\":$([ "$n" = 0 ] && echo true || echo false)}"
F
chmod +x "$W/wakron"; export POSITION_FILE="$W/pos" EVERY=0.1 SAY= END=
follow() { t=$1; shift; PATH="$W:$PATH" timeout "$t" examples/follow-results.sh "$@" >"$W/out" 2>"$W/err"; }

follow 1 cat; [ "$(cat "$W/pos")" = 3 ] && [ ! -s "$W/out" ]; check "starts from now on" $?
echo 0 >"$W/pos"; follow 1 cat; [ "$(tr -d '\n' <"$W/out")" = '{"run_id":"r1"}{"run_id":"r2"}{"run_id":"r3"}' ] && [ "$(cat "$W/pos")" = 3 ] && [ "$(grep -c 'are lost' "$W/err")" = 1 ]; check "all results once, and a word about lost ones" $?
echo 1 >"$W/pos"; follow 1 sh -c 'cat; exit 1'; [ "$(cat "$W/pos")" = 1 ] && [ "$(grep -c r2 "$W/out")" -gt 1 ] && ! grep -q r3 "$W/out"; check "a failed command gets the run again" $?
SAY='"code": "CURSOR_INVALID"' END=1 follow 5 cat; [ $? = 1 ] && [ "$(cat "$W/pos")" = 1 ]; check "stops when it is refused" $?
SAY='scheduler is not reachable' END=3 follow 1 cat; [ $? = 124 ] && [ "$(cat "$W/pos")" = 1 ]; check "waits for the scheduler" $?
SAY='"code": "STORE_FAILED"' END=1 follow 1 cat; [ $? = 124 ]; check "asks again after a disk error" $?
follow 3 sh -c 'cat >/dev/null; sleep 2' & sleep 0.5; PATH="$W:$PATH" timeout 5 examples/follow-results.sh cat >/dev/null 2>"$W/err2"; r=$?; wait; [ $r = 1 ] && grep -q POSITION_FILE "$W/err2"; check "one position file, one reader" $?
mkdir "$W/few"; for c in sh sed dirname wakron; do ln -s "$(PATH="$W:$PATH" command -v $c)" "$W/few/"; done
rm "$W/pos"; PATH="$W/few" /bin/sh examples/follow-results.sh cat 2>"$W/err"; [ $? = 2 ] && [ ! -e "$W/pos" ]; check "says that jq is missing" $?
exit $bad
