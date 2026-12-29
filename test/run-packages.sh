#!/bin/bash
# Install the packages and run install.sh in clean Debian, Ubuntu and Alpine containers.
set -u
cd "$(dirname "$0")/.."; [ -n "${SKIP_BUILD:-}" ] || deploy/package.sh || exit 1
arch=$(go env GOARCH); out=$(mktemp -d); trap 'rm -rf "$out"' EXIT
check='set -e
  [ "$(readlink -f /usr/bin/wakron)" = /usr/lib/wakron/bin/wakron ]
  mkdir -p /tmp/w/config; printf "version: 2\nagents: []\n" >/tmp/w/config/agents.yaml
  WAKRON_DIR=/tmp/w wakron serve 2>/tmp/log & sleep 1
  WAKRON_DIR=/tmp/w wakron agents.list | grep -qF "[]"; kill %1 2>/dev/null || kill $!
  printf "version: 2\nschedules: []\n" >/tmp/s.yaml; mkdir -p /schedule-status
  /usr/lib/wakron/bin/wakron-check /tmp/s.yaml 2>&1 | grep -q limits.json; echo installed'
script='set -e; mkdir -p /r/latest/download; cp /d/* /r/latest/download; WAKRON_RELEASES_URL=file:///r sh </install.sh; ~/.local/bin/wakron --help 2>&1 | grep -q serve; echo installed'
one() { # name image command
  if timeout 240 docker run --rm --name "wrtest-pkg-$1" -v "$PWD/dist:/d:ro" -v "$PWD/install.sh:/install.sh:ro" "$2" sh -c "$3" >"$out/$1" 2>&1 && grep -q '^installed' "$out/$1"
  then echo "ok: $1"; else echo "FAIL: $1"; tail -15 "$out/$1"; touch "$out/failed"; fi
}
deb="apt-get update -qq; apt-get install -y -qq --no-install-recommends /d/wakron_linux_$arch.deb; test -f /usr/lib/systemd/user/wakron.service; $check; apt-get install -y -qq --reinstall --no-install-recommends /d/wakron_linux_$arch.deb; apt-get remove -y -qq wakron; [ ! -e /usr/bin/wakron ]"
one debian debian:stable-slim "$deb" & one ubuntu ubuntu:24.04 "$deb" &
one alpine alpine:3 "apk add -q --allow-untrusted /d/wakron_linux_$arch.apk; $check; apk del -q wakron; [ ! -e /usr/bin/wakron ]" &
one script-debian debian:stable-slim "apt-get update -qq; apt-get install -y -qq curl; $script" &
one script-alpine alpine:3 "apk add -q curl; $script" & wait
[ ! -e "$out/failed" ]
