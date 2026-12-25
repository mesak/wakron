# WakeBell

English | [繁體中文](README.zh-TW.md)

A scheduler for AI agents that runs outside their containers. An agent edits its own `schedules.yaml`; WakeBell validates it, keeps time, and wakes the agent through Docker.

**Status: proof of concept.** Not yet used in production.

- **Agents decide when to wake up**: at fixed times, at intervals, once at a given time, or on an external event.
- **You set the limits**: minimum interval, runs per day, run time and failure cut-offs live in a file the agent cannot reach.
- **A bad edit does not stop the schedule**: a file is applied only if all of it is valid. Otherwise the previous version stays active.
- **Restarting the scheduler does not interrupt running tasks**: it picks them up again and does not run them twice.

## Quick start

You need Linux, Docker and Go, and your user must be able to run `docker`. This demo uses a fake agent that only echoes its task, so it costs no model usage.

**1. Build and configure**

```bash
git clone https://github.com/mesak/wakebell.git && cd wakebell && ./build.sh
export PATH="$PWD/bin:$PATH" BIN="$PWD/bin"
export WAKEBELL_DIR=~/wakebell-demo
mkdir -p "$WAKEBELL_DIR/config"
cat > "$WAKEBELL_DIR/config/agents.yaml" <<YAML
version: 2
agents:
  - id: demo
    container: wakebell-demo-agent
    user: "$(id -u)"
    command: ["sh", "-c", "echo I received this task:; cat"]
    limits:
      min_interval: 10s
YAML
```

**2. Start the scheduler**

Start it before you create the container, because it creates the folders to mount. In the other order, Docker creates them owned by root.

```bash
nohup wakebell serve > "$WAKEBELL_DIR/wakebell.log" 2>&1 &
sleep 2; cat "$WAKEBELL_DIR/wakebell.log"
```

**3. Create the agent container**

```bash
A="$WAKEBELL_DIR/agents/demo"
docker run -d --init --name wakebell-demo-agent --user "$(id -u)" \
  -v "$A/schedule:/schedule" \
  -v "$A/runs:/schedule-run" \
  -v "$A/status:/schedule-status:ro" \
  -v "$BIN:/schedule-bin:ro" \
  alpine:3 sleep infinity
```

**4. Write a schedule, as the agent would**

```bash
docker exec -i wakebell-demo-agent sh -c '
cat > /schedule/.draft.yaml
/schedule-bin/wakebell-check /schedule/.draft.yaml && mv /schedule/.draft.yaml /schedule/schedules.yaml' <<YAML
version: 2
schedules:
  - id: hello
    name: Say hello
    schedule: {every: 10s}
    prompt: Say good morning.
  - id: on-order
    name: New order
    schedule: {on: new-order, debounce: 1s}
    prompt: Process this order.
YAML
```

**5. Send an event, then check the results**

```bash
sleep 12
wakebell event.emit agent_id=demo event=new-order event_id=order-1 payload='{"id":1}'
sleep 3
wakebell runs.list agent_id=demo limit=3
```

It works if you see `"status": "success"` and the task text in `output`.

**6. Remove the demo**

```bash
docker rm -f wakebell-demo-agent
kill %1; sleep 1
rm -rf "$WAKEBELL_DIR"
```

## Connect a real agent

[`examples/claude-agent/`](examples/claude-agent/) runs Claude Code. Its [`CLAUDE.md`](examples/claude-agent/CLAUDE.md) tells the agent how to edit its schedule and report results; you can adapt it for other agents.

In `agents.yaml`, `command` is what runs at each wake-up. The task arrives on stdin and the report goes to stdout. The exit code gives the outcome: `0` done, `10` nothing to do, `20` a person is needed, anything else is a failure.

Any `limits` you leave out use these defaults:

| Field | Default | Meaning |
|---|---|---|
| `max_schedules` | 30 | Most schedules an agent can have |
| `min_interval` | 5m | Shortest interval |
| `max_runs_per_day` | 48 | Most wake-ups per day for the whole agent |
| `min_event_gap` | 10s | Shortest gap between event wake-ups |
| `default_timeout` | 10m | Used when a schedule has no `timeout` |
| `lanes` | `default`: 1 slot, up to 30m; `long`: 1 slot, up to 12h | How many runs at once, and for how long |
| `queue_timeout` | 10m | A run that waits longer is skipped |
| `stall_after` | 15m | Time without output before a run is marked as possibly stuck; it is not stopped |
| `max_output_bytes` | 10485760 | Most output kept per run |
| `max_consecutive_failures` | 3 | Failures in a row before a schedule stops |
| `max_failures_per_day` | 10 | Failures per day before the whole agent is paused |

For container requirements, troubleshooting and maintenance, see the [operations manual](docs/manual.md).

## Commands

Set `WAKEBELL_DIR`, then run `wakebell METHOD name=value`.

| To do this | Run |
|---|---|
| List agents | `agents.list` |
| List schedules and next run times | `schedules.list agent_id=demo` |
| List runs | `runs.list agent_id=demo schedule_id=hello status=failure limit=20` |
| Show one run | `runs.get agent_id=demo run_id=...` |
| Run now | `run.now agent_id=demo schedule_id=hello` |
| Cancel a run | `run.cancel agent_id=demo run_id=...` |
| Send an event | `event.emit agent_id=demo event=new-order event_id=order-1 payload='{"id":1}'` |
| Pause or resume an agent | `agent.pause agent_id=demo` / `agent.resume agent_id=demo` |
| Pause or resume a schedule | `schedule.pause agent_id=demo schedule_id=hello` / `schedule.resume ...` |
| Read the schedule file | `file.get agent_id=demo` |
| Write the schedule file | `file.put agent_id=demo expected_sha256=... content=@new.yaml` |
| Show earlier versions | `file.history agent_id=demo` |
| Reload the configuration | `config.reload` |

## Run as a service

`deploy/push-host.sh HOST` installs WakeBell over SSH into `~/dockerFiles/wakebell` on the remote host, as a systemd user service that starts at boot. First run `loginctl enable-linger` on that host and create `~/dockerFiles/wakebell/data/config/agents.yaml`.

## Run with Docker

The scheduler can also run in a container, so you do not need Go. The image will be published as `ghcr.io/mesak/wakebell` with the first release, `v0.1.0`. Until then, build it yourself from the repository root:

```bash
docker build -t ghcr.io/mesak/wakebell .
```

[`examples/compose/`](examples/compose/) starts the scheduler and a demo agent:

```bash
cd examples/compose
mkdir -p data
printf 'UID_GID=%s:%s\nDOCKER_GID=%s\n' "$(id -u)" "$(id -g)" "$(stat -c %g /var/run/docker.sock)" > .env
docker compose up -d
docker compose exec wakebell wakebell agents.list
```

Then write a schedule as in step 4 of the [quick start](#quick-start), using the container name `wakebell-compose-demo`. Run other commands the same way as `agents.list` above. To remove the demo, run `docker compose down` and delete `data`.

Create `data` yourself first; otherwise Docker creates it owned by root. In your own agent image, one line adds the validator and the run supervisor, so you do not need to mount `/schedule-bin`:

```dockerfile
COPY --from=ghcr.io/mesak/wakebell /schedule-bin /schedule-bin
```

## Security

- Never mount `docker.sock` or `wakebell.sock` into an agent container. Either one would let the agent control the host. Only the scheduler's own container needs `docker.sock`.
- `max_runs_per_day` limits wake-ups, not cost. Set a spending limit with your model provider.
- An agent can fill the disk that holds `schedule/` and `runs/`. For production, use a file system with quotas.

## Known limits

WakeBell runs on a single host and does not retry failed runs. Notifications, a web interface and the content of tasks are out of scope; the agent or other programs handle them. Runs longer than 8 hours, Docker restarts and host reboots have not been verified yet.

## Tests

```bash
test/run-unit.sh                                             # rules and a 30-day simulation, about 1 minute
go test -tags e2e -count=1 -parallel 10 ./test/e2e           # real containers, about 1 minute
SOAK=15m go test -tags e2e -count=1 -timeout 40m -run TestSoak ./test/e2e
```

The container tests only create and delete containers whose names start with `wbtest`.

## Layout

| Path | Contents |
|---|---|
| `internal/spec` | YAML rules, shared by the scheduler and `wakebell-check` |
| `internal/engine` | Triggers, queues, failure cut-offs, events, container runs |
| `internal/store` | SQLite |
| `internal/docker` | Docker Engine API (exec features only) |
| `internal/api` | Unix socket |
| `cmd/wakebell-exec` | Supervises each run inside the container |

## License

[MIT](LICENSE)
