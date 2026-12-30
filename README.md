# Wakron

English | [繁體中文](README.zh-TW.md)

A scheduler for AI agents that runs outside their containers. The name is *wake* + *cron*, pronounced "WAKE-ron". An agent edits its own `schedules.yaml`; Wakron validates it, keeps time, and wakes the agent through Docker.

**Status: early release.** Not yet used in production.

https://github.com/user-attachments/assets/9b3bec01-220a-442b-a51b-711e5a82d880

<sub>40-second film. Music: "Eunoia" by [Nihilore](https://www.nihilore.com/), [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/), shortened and mixed with sound effects.</sub>

- **Agents decide when to wake up**: at fixed times, at intervals, once at a given time, or on an external event.
- **You set the limits**: minimum interval, runs per day, run time and failure cut-offs live in a file the agent cannot reach.
- **A bad edit does not stop the schedule**: a file is applied only if all of it is valid. Otherwise the previous version stays active.
- **Restarting the scheduler does not interrupt running tasks**: it picks them up again and does not run them twice.

## What it is for

- **A daily job for an agent.** Run Wakron as a service and write the schedule yourself. You need no agent framework, only a container with a command-line agent such as Claude Code or Codex. For example, a report every morning:

  ```yaml
  version: 2
  schedules:
    - id: morning-report
      name: Morning report
      schedule: {cron: "0 8 * * *", timezone: Asia/Taipei}
      prompt: Collect yesterday's sales figures and email me a summary.
  ```

- **A part of your own AI assistant.** The agent plans its own follow-ups, and your other programs wake it with events. Wakron is only the clock: chat, memory and tools are up to you.

Wakron does not deliver results. The agent sends them with its own tools, or your program reads them with `wakron runs.list`.

## Install

The host needs Linux and Docker Engine 25 or later. There are builds for `amd64` and `arm64`.

**Any Linux**, without root:

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

It checks the download against its checksum and installs into `~/.local/share/wakron/bin`, with a `wakron` link in `~/.local/bin`. To update, run it again. To also run Wakron as a service, end the command with `| sh -s -- --service`.

**Debian and Ubuntu** (use `arm64` instead of `amd64` on ARM):

```bash
curl -fsSLO https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.deb
sudo apt install ./wakron_linux_amd64.deb
systemctl --user enable --now wakron
```

**Alpine** (as root). The package has no OpenRC service, so start `wakron serve` yourself:

```bash
wget https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.apk
apk add --allow-untrusted ./wakron_linux_amd64.apk
```

`--allow-untrusted` is needed because the package is not signed. As a service, Wakron keeps its data in `~/.local/share/wakron/data`; run `loginctl enable-linger` to keep it running after you log out.

## Quick start

Your user must be able to run `docker`. Then one command sets up an agent:

```bash
wakron init
```

It asks which agent, when to run every day and what to do. Then it builds a container, starts the scheduler, has you log in, and runs the task once. Nothing you already have is overwritten. If it stops halfway, run it again with the same name.

To look around first, use the demo. It only repeats its task and uses no model:

```bash
wakron init --agent demo --name demo --at 08:00 --task "Say good morning." --run
wakron runs.list agent_id=demo limit=3
```

To remove the demo, delete its entry from `~/.local/share/wakron/data/config/agents.yaml`, then run:

```bash
wakron config.reload
docker rm -f wakron-demo && docker rmi wakron-demo
rm -r ~/.local/share/wakron/data/{agents,setup}/demo
```

## Change what the agent does

Everything `init` makes is a plain file in `~/.local/share/wakron/data`:

| File | Contents |
|---|---|
| `agents/NAME/schedule/schedules.yaml` | When to wake up and what to do. The agent edits it too; a change takes effect in about a second |
| `config/agents.yaml` | The limits. Run `wakron config.reload` after a change |
| `setup/NAME/workspace/` | The agent's working folder, with its rules in `CLAUDE.md` or `AGENTS.md` |
| `setup/NAME/agent.env` | Model and other settings. Run `setup/NAME/up.sh` after a change |
| `setup/NAME/Dockerfile` | The programs in the container. Run `setup/NAME/up.sh` after a change, or `setup/NAME/up.sh update` to get the newest version of the agent |

The agent can do anything inside its container, including reading its own login and using the network. Give it only the files and keys it needs.

## Connect another agent

`wakron init --agent custom` prints the settings for a container of your own. The images for [Claude Code](examples/claude-agent/) and [Codex](examples/codex-agent/) are good starting points. [`CLAUDE.md`](examples/claude-agent/CLAUDE.md) tells the agent how to edit its schedule and report results; it works for any agent.

In `agents.yaml`, `command` is what runs at each wake-up. The task arrives on stdin and the report goes to stdout. The exit code gives the outcome: `0` done, `10` nothing to do, `20` a person is needed, anything else is a failure.

Some CLIs exit with `0` even when the agent could not do the work; both Claude Code and Codex do. Call them from a small script that turns the agent's answer into an exit code, like the example's [`agent-run`](examples/claude-agent/agent-run).

Any `limits` you leave out use these defaults:

| Field | Default | Meaning |
|---|---|---|
| `max_schedules` | 30 | Most schedules an agent can have |
| `min_interval` | 5m | Shortest interval; at least 1s |
| `max_runs_per_day` | 48 | Most wake-ups per day for the whole agent |
| `min_event_gap` | 10s | Shortest gap between event wake-ups |
| `default_timeout` | 10m | Used when a schedule has no `timeout` |
| `lanes` | `default`: 1 slot, up to 30m; `long`: 1 slot, up to 12h | How many runs at once, and for how long. For these two, a field you leave out keeps its default; a lane of your own needs both `slots` and `max_timeout` |
| `queue_timeout` | 10m | A run that waits longer is skipped |
| `stall_after` | 15m | Time without output before a run is marked as possibly stuck; it is not stopped |
| `max_output_bytes` | 10485760 | Most output kept per run |
| `max_consecutive_failures` | 3 | Failures in a row before a schedule stops |
| `max_failures_per_day` | 10 | Failures per day before the whole agent is paused |

For container requirements, troubleshooting and maintenance, see the [operations manual](docs/manual.md).

## Commands

Run `wakron METHOD name=value`. Set `WAKRON_DIR` if the data is not in `~/.local/share/wakron/data`.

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

`deploy/push-host.sh HOST` installs Wakron over SSH into `~/dockerFiles/wakron` on the remote host, as a systemd user service that starts at boot. First run `loginctl enable-linger` on that host and create `~/dockerFiles/wakron/data/config/agents.yaml`.

## Run with Docker

The scheduler can also run in a container, so you do not need Go. Images are published for `amd64` and `arm64`:

```bash
docker pull ghcr.io/mesak/wakron:0.2.0
```

To build it yourself, run `docker build -t ghcr.io/mesak/wakron .` in the repository root.

[`examples/compose/`](examples/compose/) starts the scheduler and a demo agent:

```bash
cd examples/compose
mkdir -p data
printf 'UID_GID=%s:%s\nDOCKER_GID=%s\n' "$(id -u)" "$(id -g)" "$(stat -c %g /var/run/docker.sock)" > .env
docker compose up -d
docker compose exec wakron wakron agents.list
```

Then write a schedule, as the agent would:

```bash
docker exec -i wakron-compose-demo sh -c '
cat > /schedule/.draft.yaml
/schedule-bin/wakron-check /schedule/.draft.yaml && mv /schedule/.draft.yaml /schedule/schedules.yaml' <<YAML
version: 2
schedules:
  - id: hello
    name: Say hello
    schedule: {every: 5m}
    prompt: Say good morning.
YAML
```

Run other commands the same way as `agents.list` above. To remove the demo, run `docker compose down` and delete `data`.

Create `data` yourself first; otherwise Docker creates it owned by root. In your own agent image, one line adds the validator and the run supervisor, so you do not need to mount `/schedule-bin`:

```dockerfile
COPY --from=ghcr.io/mesak/wakron /schedule-bin /schedule-bin
```

## Security

- Never mount `docker.sock` or `wakron.sock` into an agent container. Either one would let the agent control the host. Only the scheduler's own container needs `docker.sock`.
- `max_runs_per_day` limits wake-ups, not cost. Set a spending limit with your model provider.
- The agent writes its own `guard` commands. A `guard` that finds nothing to do is not counted, although it may itself have called a model, for up to 5 minutes each time.
- An agent can fill the disk that holds `schedule/` and `runs/`. For production, use a file system with quotas.

## Known limits

Wakron runs on a single host and does not retry failed runs. If the container was not running at the scheduled time, `catchup: latest` makes up for it. Notifications, a web interface and the content of tasks are out of scope; the agent or other programs handle them. Runs longer than 9 hours, Docker restarts and host reboots have not been verified yet.

## Tests

```bash
test/run-unit.sh                                             # rules and a 30-day simulation, about 1 minute
go test -tags e2e -count=1 -parallel 10 ./test/e2e           # real containers, about 1 minute
test/run-image.sh                                            # the image and the compose example
test/run-install.sh && test/run-packages.sh                  # the installer, and the packages in Debian, Ubuntu and Alpine
test/run-init.sh                                             # wakron init, from installing to a finished run
SOAK=15m go test -tags e2e -count=1 -timeout 40m -run TestSoak ./test/e2e
```

The container tests only create and delete containers whose names start with `wrtest`; the image test uses `wakron-compose-demo`.

## Layout

| Path | Contents |
|---|---|
| `internal/spec` | YAML rules, shared by the scheduler and `wakron-check` |
| `internal/engine` | Triggers, queues, failure cut-offs, events, container runs |
| `internal/store` | SQLite |
| `internal/docker` | Docker Engine API (exec features only) |
| `internal/api` | Unix socket |
| `cmd/wakron-exec` | Supervises each run inside the container |

## License

[MIT](LICENSE)
