#!/bin/sh
# Build the image, start the compose example from it and wait for one successful run.
set -e
cd "$(dirname "$0")/.."
docker build -q -t ghcr.io/mesak/wakron . >/dev/null
d=$(mktemp -d); cp -r examples/compose/. "$d"; cd "$d"; mkdir -p data
printf 'UID_GID=%s:%s\nDOCKER_GID=%s\n' "$(id -u)" "$(id -g)" "$(stat -c %g /var/run/docker.sock)" >.env
trap 'docker compose down -t 1 --rmi local >/dev/null 2>&1; rm -rf "$d"' EXIT
docker compose up -d --quiet-pull # waits until the scheduler is healthy
docker exec -i wakron-compose-demo sh -c 'cat >/schedule/.d.yaml; /schedule-bin/wakron-check /schedule/.d.yaml >/dev/null && mv /schedule/.d.yaml /schedule/schedules.yaml' <<Y
version: 2
schedules:
  - {id: hello, name: Hello, prompt: from the image, schedule: {every: 10s}}
Y
for _ in $(seq 30); do
  sleep 1
  docker compose exec -T wakron wakron runs.list agent_id=demo status=success | grep -q 'from the image' && { echo "image: ok"; exit 0; }
done
docker compose logs wakron; echo "image: no successful run"; exit 1
