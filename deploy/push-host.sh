#!/bin/sh
# Install or update WakeBell on HOST as a user service (needs `loginctl enable-linger`).
set -e
host=${1:?usage: push-host.sh HOST}; cd "$(dirname "$0")/.."; ./build.sh
ssh "$host" 'mkdir -p ~/dockerFiles/wakebell/bin ~/dockerFiles/wakebell/data/config ~/.config/systemd/user && test -f ~/dockerFiles/wakebell/data/config/agents.yaml || { echo "create data/config/agents.yaml first"; exit 1; }'
rsync -a bin/ "$host:dockerFiles/wakebell/bin/"
rsync -a deploy/wakebell.service "$host:.config/systemd/user/"
ssh "$host" 'systemctl --user daemon-reload && systemctl --user enable -q wakebell && systemctl --user restart wakebell && sleep 2 && systemctl --user is-active wakebell'
