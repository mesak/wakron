#!/bin/sh
# Install or update Wakron on HOST as a user service (needs `loginctl enable-linger`).
set -e
host=${1:?usage: push-host.sh HOST}; cd "$(dirname "$0")/.."
case $(ssh "$host" uname -m) in x86_64) arch=amd64 ;; aarch64) arch=arm64 ;; *) echo "unsupported CPU" >&2; exit 1 ;; esac
GOOS=linux GOARCH=$arch ./build.sh
ssh "$host" 'mkdir -p ~/dockerFiles/wakron/bin ~/dockerFiles/wakron/data/config ~/.config/systemd/user && test -f ~/dockerFiles/wakron/data/config/agents.yaml || { echo "create data/config/agents.yaml first"; exit 1; }'
rsync -a bin/ "$host:dockerFiles/wakron/bin/"
rsync -a deploy/wakron.service "$host:.config/systemd/user/"
ssh "$host" 'systemctl --user daemon-reload && systemctl --user enable -q wakron && systemctl --user restart wakron && sleep 2 && systemctl --user is-active wakron'
