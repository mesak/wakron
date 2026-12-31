#!/bin/sh
# Hands every finished run to a command of yours, as JSON on stdin:
#   ./follow-results.sh ./my-notify            all results
#   FILTER='status=blocked' ./follow-results.sh ./my-notify    only what needs a person
# Runs on the host and needs jq and flock. It continues where it stopped. When the command
# fails, the run is offered again, so the same run can arrive twice: compare run_id.
# To run more than one, give each its own file: POSITION_FILE=~/.local/state/my-notify
[ $# -gt 0 ] || { sed -n '2,7s/^# \{0,1\}//p' "$0"; exit 2; }
for c in wakron jq flock; do command -v $c >/dev/null || { echo "$c is missing" >&2; exit 2; }; done
pos=${POSITION_FILE:-$HOME/.local/state/wakron-results}
mkdir -p "$(dirname "$pos")" && exec 9>"$pos.lock" || exit 1
flock -n 9 || { echo "Another follow-results.sh uses $pos; set POSITION_FILE to a file of its own." >&2; exit 1; }
get() { printf '%s' "$page" | jq "$@"; }
save() { n=$(get -e .next) && echo "$n" >"$pos.new" && mv "$pos.new" "$pos"; }
ask() { # try again later when the scheduler is away; stop when it refuses the question
  page=$(wakron runs.finished "$@" 2>&1) && return 0
  case $?$page in 3*|1*STORE_FAILED*) echo "$page" >&2; return 1 ;; esac
  echo "$page" >&2
  echo "If the database is a new one, remove $pos to start again from now on." >&2
  exit 1
}
while :; do
  if [ ! -s "$pos" ]; then # the first time: start with what ends from now on
    ask && save
  elif ask after="$(cat "$pos")" limit=1 $FILTER; then
    ! get -e .missed >/dev/null || echo "Some results are lost: they were deleted before they were read." >&2
    if [ "$(get '.runs | length')" = 0 ]; then
      save
    elif get -c '.runs[0]' | "$@" 9>&-; then
      save && continue
    fi
  fi
  sleep "${EVERY:-5}"
done
