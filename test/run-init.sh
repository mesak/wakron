#!/bin/bash
# wakron init: from the install script to a finished run, on a host without anything but Docker.
set -u
cd "$(dirname "$0")/.."; [ -n "${SKIP_BUILD:-}" ] || deploy/package.sh || exit 1
export W; W=$(mktemp -d /tmp/wrinit.XXXXXX); n=wrtest-init$$; bad=0
clean() {
  docker rm -f $n "wakron-$n" "wakron-$n-s" >/dev/null 2>&1; docker rmi "wakron-$n" "wakron-$n-s" >/dev/null 2>&1
  [ ! -s "$W/pid" ] || kill "$(cat "$W/pid")" 2>/dev/null
  docker run --rm -v "$W:/w" alpine:3 sh -c 'rm -rf /w/* /w/.[a-z]*'; rmdir "$W"
}
trap clean EXIT
check() { if [ "$2" = 0 ]; then echo "ok: $1"; else echo "FAIL: $1"; tail -25 "$W/out"; bad=1; fi; }
mkdir -p "$W/rel/latest/download"; cp dist/* "$W/rel/latest/download/"; cp install.sh "$W/"

# As root, without systemd and without BuildKit. The same path inside and outside keeps the mounts valid.
docker run --name $n -v /var/run/docker.sock:/var/run/docker.sock -v "$W:$W" -e HOME="$W" -e WAKRON_RELEASES_URL="file://$W/rel" debian:stable-slim sh -c "
  set -e; apt-get update -qq; apt-get install -y -qq --no-install-recommends curl ca-certificates docker-cli >/dev/null
  sh $W/install.sh; w=$W/.local/bin/wakron
  \$w init --agent demo --name $n --at 07:30 --task 'Say \"hi\": now' --run </dev/null
  \$w init --agent demo --name $n --run </dev/null
  ! \$w init --agent claude --name $n </dev/null
  ! \$w init --agent demo --name Bad_Name --at 1:00 --task x </dev/null
  cp $W/.local/share/wakron/data/config/agents.yaml /tmp/before
  \$w init --agent custom --name $n-own </dev/null
  cmp /tmp/before $W/.local/share/wakron/data/config/agents.yaml
  \$w runs.list agent_id=$n status=success | grep -c run_id | grep -qx 2; echo ALL-GOOD" >"$W/out" 2>&1
grep -q '^ALL-GOOD' "$W/out" && grep -q 'Say "hi": now' "$W/out" && grep -q 'T07:30:00' "$W/out"; check "install, set up, run, continue, refuse" $?
docker rm -f $n "wakron-$n" >/dev/null 2>&1

# With systemd: a stand-in starts what the unit says. An existing configuration survives.
mkdir -p "$W/h/fake" "$W/h/.local/share/wakron/data/config"; h=$W/h
printf '# mine\nversion: 2\nagents:\n  - id: old # keep\n    container: none\n    command: [x]\n' >"$h/.local/share/wakron/data/config/agents.yaml"
cat >"$h/fake/systemctl" <<'F'
#!/bin/bash
u=$HOME/.config/systemd/user/wakron.service
case "$*" in
  *" cat "*) [ -e "$u" ] ;;
  *enable*) export "$(sed -n 's/^Environment="\(.*\)"/\1/p' "$u")"; eval "setsid $(sed -n 's/^ExecStart=//p' "$u") >/dev/null 2>&1 & echo \$! >$W/pid" ;;
esac
F
chmod +x "$h/fake/systemctl"; mkdir "$h/bin"; tar -xzf "dist/wakron_linux_$(go env GOARCH).tar.gz" -C "$h/bin"
printf '3\nNot Valid\n%s\n25:00\n08:00\n\nWater the plants\ny\n' "$n-s" |
  env -u WAKRON_DIR -u XDG_DATA_HOME -u XDG_CONFIG_HOME HOME="$h" DOCKER_CONFIG="${DOCKER_CONFIG:-$HOME/.docker}" PATH="$h/fake:$PATH" script -qec "$h/bin/wakron init" /dev/null >"$W/out" 2>&1
grep -q 'It works' "$W/out" && grep -q 'Water the plants' "$W/out" && grep -q '^# mine' "$h/.local/share/wakron/data/config/agents.yaml" && grep -q 'id: old # keep' "$h/.local/share/wakron/data/config/agents.yaml" && [ -e "$h/.config/systemd/user/wakron.service" ]
check "questions, service, existing configuration kept" $?

# The wrapper for Codex, with a stand-in that cannot fail by exit code.
printf '#!/bin/sh\nwhile [ $# -gt 1 ]; do [ "$1" != -o ] || o=$2; shift; done; cat >/dev/null; printf "%%b" "$SAY" >"$o"; exit ${END:-0}\n' >"$h/fake/codex"; chmod +x "$h/fake/codex"
r=0; while read -r want end say; do
  SAY=$say END=$end PATH="$h/fake:$PATH" sh examples/codex-agent/agent-run </dev/null >/dev/null 2>&1; [ $? = "$want" ] || { r=1; echo "expected $want for $say" >>"$W/out"; }
done <<'C'
0 0 text\nRESULT: done\n\n
10 0 RESULT: nothing
20 0 **RESULT: blocked**
1 0 RESULT: done\nbut then more
1 0 I could not read the files.
1 3 RESULT: done
C
check "Codex result to exit code" $r
exit $bad
