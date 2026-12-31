#!/bin/sh
# Hands every finished run to a command of yours, as JSON on stdin:
#   ./follow-results.sh ./my-notify            all results
#   FILTER='status=blocked' ./follow-results.sh ./my-notify    only what needs a person
# Runs on the host and needs jq. It continues where it stopped. When the command fails,
# the run is offered again, so the same run can arrive twice: compare run_id.
[ $# -gt 0 ] || { sed -n '2,6s/^# \{0,1\}//p' "$0"; exit 2; }
pos=${POSITION_FILE:-$HOME/.local/state/wakron-results}
mkdir -p "$(dirname "$pos")"
save() { echo "$1" >"$pos.new" && mv "$pos.new" "$pos"; }
while :; do
  if [ ! -s "$pos" ]; then # the first time: start with what ends from now on
    page=$(wakron runs.finished) && save "$(printf '%s' "$page" | jq .next)"
  elif page=$(wakron runs.finished after="$(cat "$pos")" limit=1 $FILTER); then
    if [ "$(printf '%s' "$page" | jq '.runs | length')" = 0 ]; then
      save "$(printf '%s' "$page" | jq .next)"
    elif printf '%s' "$page" | jq -c '.runs[0]' | "$@"; then
      save "$(printf '%s' "$page" | jq .next)"; continue
    fi
  fi
  sleep "${EVERY:-5}"
done
