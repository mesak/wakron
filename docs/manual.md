# Wakron manual

English | [繁體中文](manual.zh-TW.md)

Everything about setting up and running Wakron. New here? Start with the one-page [quick start](quickstart.md). The agent itself needs [`CLAUDE.md`](../examples/claude-agent/CLAUDE.md) instead.

1. [Install, update and remove](#1-install-update-and-remove)
2. [Set up an agent with `wakron init`](#2-set-up-an-agent-with-wakron-init)
3. [Write schedules](#3-write-schedules)
4. [Set limits in `agents.yaml`](#4-set-limits-in-agentsyaml)
5. [Connect your own container](#5-connect-your-own-container)
6. [Commands](#6-commands)
7. [Troubleshooting](#7-troubleshooting)
8. [Other ways to run the scheduler](#8-other-ways-to-run-the-scheduler)
9. [Maintenance](#9-maintenance)

`$WAKRON_DIR` below is the data folder. Unless you set it yourself, it is `~/.local/share/wakron/data`.

## 1. Install, update and remove

The host needs Linux and Docker Engine 25 or later. There are builds for `amd64` and `arm64`. Your user must be able to run `docker`.

### Any Linux

No root needed:

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

The script checks the download against its checksum and installs into `~/.local/share/wakron/bin`, with a `wakron` link in `~/.local/bin`. To also start Wakron as a service, end the command with `| sh -s -- --service`; `wakron init` does this too when it is needed.

### Debian and Ubuntu

Use `arm64` instead of `amd64` on ARM:

```bash
curl -fsSLO https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.deb
sudo apt install ./wakron_linux_amd64.deb
systemctl --user enable --now wakron
```

### Alpine

Run this as root. The package has no OpenRC service, so start `wakron serve` yourself:

```bash
wget https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.apk
apk add --allow-untrusted ./wakron_linux_amd64.apk
```

`--allow-untrusted` is needed because the package is not signed.

### Update

Install again the same way, then run `systemctl --user restart wakron`. Running tasks are not interrupted.

### Remove

First remove each agent, as shown [below](#remove-an-agent). Then, for an installation made by the script:

```bash
systemctl --user disable --now wakron
rm ~/.config/systemd/user/wakron.service ~/.local/bin/wakron
rm -r ~/.local/share/wakron     # also deletes schedules, records and agent logins
```

## 2. Set up an agent with `wakron init`

`wakron init` asks which agent, its name, when to run every day and what to do. Then it builds a container, starts the scheduler, has you log in and runs the task once. Nothing you already have is overwritten. If it stops halfway, run it again with the same name. Run it with another name to add another agent.

To answer in advance:

| Option | Meaning |
|---|---|
| `--agent KIND` | `claude`, `codex`, `demo` (uses no model) or `custom` (only prints settings) |
| `--name NAME` | Lowercase letters, digits and single dashes |
| `--at HH:MM` | When to run every day |
| `--task TEXT` | What the agent has to do |
| `--run` / `--no-run` | Run the task once now, or do not, without asking |

### The files it makes

All of them are plain files in `$WAKRON_DIR`:

| File | Contents |
|---|---|
| `agents/NAME/schedule/schedules.yaml` | When to wake up and what to do. The agent edits it too; a change takes effect in about a second |
| `config/agents.yaml` | The limits. Run `wakron config.reload` after a change |
| `setup/NAME/workspace/` | The agent's working folder, `/workspace` in the container, with its rules in `CLAUDE.md` or `AGENTS.md` |
| `setup/NAME/agent.env` | Model, keys and other settings. Run `setup/NAME/up.sh` after a change |
| `setup/NAME/Dockerfile` | The programs in the container. Run `setup/NAME/up.sh` after a change, or `setup/NAME/up.sh update` to get the newest version of the agent. It refuses while something is at work in the container; `--force` ends that work. An `up.sh` made by version 0.2.0 or older has no such check: make sure that nothing is running first |

### Claude Code and Codex

- Each agent has its own login, in `setup/NAME/login`. Do not share a login with your own computer: when one of them renews it, the other may be logged out.
- The agent can do anything inside its container, including reading its own login and using the network. Give it only the files and keys it needs.
- Claude Code uses Haiku and at most 0.50 USD per run; Codex uses its default model. Change this in `agent.env`.
- Claude Code can use an API key instead of a login: put `ANTHROPIC_API_KEY=...` in `agent.env`.
- Keep keys in `agent.env`, never in the YAML. Set a spending limit with your model provider; Wakron only limits the number of wake-ups.

### Remove an agent

Delete its entry from `$WAKRON_DIR/config/agents.yaml`. Then, for an agent called `demo`:

```bash
wakron config.reload
docker rm -f wakron-demo && docker rmi wakron-demo
rm -r ~/.local/share/wakron/data/{agents,setup}/demo
```

If it was the only agent, leave `agents: []`.

## 3. Write schedules

Each agent has one `schedules.yaml`. You and the agent edit the same file. It is applied only if all of it is valid; otherwise the previous version stays active and `schedules.list` shows the errors.

```yaml
version: 2
schedules:
  - id: morning-report
    name: Morning report
    schedule: {cron: "0 8 * * 1-5", timezone: Asia/Taipei, catchup: latest}
    prompt: Summarize yesterday's work in /workspace/notes and save it as report.md.

  - id: inbox-check
    name: Inbox check
    schedule: {every: 10m}
    guard: {command: ["/schedule/guards/inbox.sh"]}
    prompt: Handle the new inbox messages.
```

### Fields of a schedule

| Field | Required | Meaning |
|---|---|---|
| `id` | yes | 3 to 64 lowercase letters, digits, `-` or `_`; unique in the file |
| `name` | yes | At most 60 characters |
| `schedule` | yes | When to run; see below |
| `prompt` | yes | The task, at most 16 KiB. Every run starts fresh, so make it complete |
| `enabled` | no | `false` turns the schedule off |
| `timeout` | no | Longest run time, such as `20m`. Default: `default_timeout` |
| `lane` | no | `default`, or `long` for tasks over 30 minutes |
| `guard` | no | A cheap check that decides whether to wake the agent |

### When to run

Set exactly one of these in `schedule`:

| Field | Runs | Example |
|---|---|---|
| `cron` | At fixed times: minute, hour, day, month, weekday (`0` is Sunday) | `"30 7 * * 1-5"` |
| `every` | At an interval | `2h` |
| `at` | Once. The UTC offset is required | `"2030-01-15T15:00:00+08:00"` |
| `on` | When an event with this name arrives | `new-order` |

You can add:

| Field | Works with | Meaning |
|---|---|---|
| `timezone` | `cron` | An IANA name. Default: the agent's `timezone` |
| `start_at`, `stop_at` | `cron`, `every` | Run only from, or until, this time |
| `catchup`, `catchup_window` | `cron`, `every`, `at` | What to do after an outage; see below |
| `debounce` | `on` | Wait until no new event has come in for this long, so that a burst becomes one run |

Durations need a unit: `30s`, `5m`, `2h`.

### After an outage

By default, a time that passes while the scheduler or the container is down is lost. To make up for it:

```yaml
schedule: {cron: "0 8 * * *", catchup: latest, catchup_window: 6h}
```

It then runs once when both are back, if that is within `catchup_window` (default 1h). Only the latest missed time is made up for. `wakron init` sets this for the daily job. Nothing is made up for after a pause, or once the agent has been started.

### Guards

A guard is a command that runs in the container before the agent does. Its exit code decides:

| Exit code | Result |
|---|---|
| `0` | There is work: wake the agent. What the guard printed is added to the task, up to 16 KiB |
| `10` | Nothing to do: skip. This does not count towards the daily limit |
| anything else | The check failed; this counts as a failure |

A guard may take 15 seconds, or up to `5m` if you set `timeout` next to `command`. Put the script in the `schedule/` folder, make it executable, and let it only check, not change anything. `run.now` skips the guard.

### Events

Your other programs can wake an agent:

```bash
wakron event.emit agent_id=demo event=new-order event_id=order-1 payload='{"id":1}'
```

Every enabled schedule with `on: new-order` gets the event, attached to its task. Give each event its own `event_id`: sending the same one again has no effect, so a repeat after an error is safe. A payload can be up to 64 KiB.

Events that arrive during a run, or while the agent is at its daily limit, wait and are delivered together later. A schedule holds at most 1000 waiting events.

## 4. Set limits in `agents.yaml`

The file is `$WAKRON_DIR/config/agents.yaml`. The agent cannot reach it. After a change, run `wakron config.reload`. If the file has an error, the command reports it and the old configuration stays active.

```yaml
version: 2
agents:
  - id: demo
    container: wakron-demo
    user: "1000"
    workdir: /workspace
    command: [/usr/local/bin/agent-run]
    timezone: Asia/Taipei
    limits:
      max_runs_per_day: 12
```

| Field | Required | Meaning |
|---|---|---|
| `id`, `container`, `command` | yes | Agent name, container name, wake-up command |
| `user`, `workdir` | no | User and working folder for the command |
| `timezone` | no | Default `Asia/Taipei` |
| `limits` | no | See below |

The top-level `max_concurrent` limits how many runs the whole host does at once. The default is 8.

Any `limits` you leave out use these defaults. `wakron init` sets `max_runs_per_day` to 12.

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

- A check every 5 minutes is 288 wake-ups a day, far above the limit. Raise it, or use a [guard](#guards).
- `min_interval` applies to each repeating schedule by itself. It does not space out one-time (`at`) schedules, or different schedules that are due at the same moment; only `max_runs_per_day` limits those.
- Runs that you start with `run.now` do not count towards the daily limit.

## 5. Connect your own container

`wakron init --agent custom` prints the settings for a container of your own. The images for [Claude Code](../examples/claude-agent/) and [Codex](../examples/codex-agent/) are good starting points.

### Container requirements

- It is a Linux container that stays running and is started with `--init`.
- It runs as the same UID as the scheduler.
- You start the scheduler first, because it creates the folders to mount.
- It has these four mounts:

| On the host | In the container | Access |
|---|---|---|
| `$WAKRON_DIR/agents/<id>/schedule` | `/schedule` | read-write |
| `$WAKRON_DIR/agents/<id>/runs` | `/schedule-run` | read-write |
| `$WAKRON_DIR/agents/<id>/status` | `/schedule-status` | read-only |
| the folder with the three Wakron programs: `~/.local/share/wakron/bin`, or `/usr/lib/wakron/bin` from a package | `/schedule-bin` | read-only |

Instead of mounting the last one, you can copy it into your image:

```dockerfile
COPY --from=ghcr.io/mesak/wakron /schedule-bin /schedule-bin
```

**Never mount `docker.sock` or `wakron.sock` into an agent container.** Either one would let the agent control the host.

### The wake-up command

`command` in `agents.yaml` runs at each wake-up:

- The task arrives on stdin; the report goes to stdout.
- It must run unattended and never stop to ask for confirmation.
- The exit code gives the outcome: `0` done, `10` nothing to do, `20` a person is needed, anything else is a failure.

Many agent CLIs exit with `0` even when the agent could not do the work; both Claude Code and Codex do. The example wrapper [`agent-run`](../examples/claude-agent/agent-run) asks the agent to end with `RESULT: done`, `RESULT: nothing` or `RESULT: blocked`, then turns that line into an exit code. Repeat the request after every task: when it is only in the rules file, agents sometimes forget it.

### Teach the agent

[`CLAUDE.md`](../examples/claude-agent/CLAUDE.md) tells an agent how to edit its schedule and report results. It works for any agent; copy it into that agent's own rules file.

## 6. Commands

Run `wakron METHOD name=value`. The answer is JSON.

| To do this | Run |
|---|---|
| List agents | `agents.list` |
| List schedules and next run times | `schedules.list agent_id=demo` |
| List runs | `runs.list agent_id=demo schedule_id=hello status=failure limit=20` |
| Follow all results | `runs.finished after=120`; see [below](#connect-other-tools) |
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

- `name=@file` reads the value from a file.
- For `file.put`, set `expected_sha256` to the `sha256` that `file.get` returned. If the file has changed since then you get `CONFLICT`; read it again and redo the edit. For an agent that has no schedule file yet, use an empty `expected_sha256=`.
- To restore an earlier version, take its content from `file.history` and write it back with `file.put`. Remove one-time (`at`) schedules that have passed, or the file is refused.
- `runs.get` shows the last 64 KiB of the output, with `output_truncated: true` when there was more. The full output, up to `max_output_bytes`, is in `$WAKRON_DIR/state/outputs/<agent>/`.
- The command exits with `0` for success, `1` if the request was refused, `2` for bad arguments, and `3` if it cannot reach the scheduler.

### Connect other tools

Any program on the host can work with Wakron: a terminal manager, a chat bot, a script. It runs `wakron` or sends one line of JSON to `$WAKRON_DIR/run/wakron.sock`. The agent's container needs neither, and must not be given the socket.

**Wake an agent.** Send `event.emit`. The answer has `held` when a schedule is paused or stopped: the event is kept, but wakes nobody until you resume the schedule.

**Follow results.** `runs.finished` without `after` returns the current position as `next`. From then on, call it with `after=` set to the last `next`. You get the runs that finished since, in the order they were stored, for all agents. Add `agent_id`, `schedule_id`, `status` or `limit` to narrow it down. After a crash, ask again from the last position you saved. Runs are kept for 30 days: `missed: true` in the answer means that some were deleted before you read them.

[`follow-results.sh`](../examples/follow-results.sh) does this and hands each result to a command of yours:

```bash
FILTER='status=blocked' ./follow-results.sh ./my-notify
```

To run several at once, give each its own `POSITION_FILE`.

The end of `output` is always there, so let the agent finish with a summary of what the next one needs to know. It is text from the agent: do not run it as a command.

**Take over in the container.** Pausing the one blocked schedule is not enough, because the agent's other schedules use the same folder and login:

1. Run `wakron agent.pause agent_id=demo`. A run at work goes on.
2. Wait until `agents.list` shows `active_runs: 0`.
3. Work in the container, for example `docker exec -it wakron-demo sh`. Wakron does not end what you start there.
4. Run `wakron agent.resume agent_id=demo`, and `schedule.resume` for a schedule that was blocked.

### Run statuses

| Status | Meaning |
|---|---|
| `queued`, `running` | Waiting for a free slot, or at work |
| `success` | Done |
| `no_op` | The agent looked and found nothing to do |
| `blocked` | A person is needed; the schedule is paused |
| `failure`, `timeout` | It failed or took too long. It is not repeated |
| `skipped` | It did not start; `reason` says why |
| `cancelled` | Stopped with `run.cancel` |
| `interrupted` | The container was restarted during the run |

## 7. Troubleshooting

Start with `schedules.list`. `errors` shows problems in the schedule file, and `state` shows the state of each schedule.

| You see | Cause | What to do |
|---|---|---|
| Something in `errors` | The file is invalid; the last valid version is still running | Fix the lines it names |
| `tripped` | The schedule failed several times in a row | Look at `runs.list status=failure` and `status=timeout`, fix the cause, then run `schedule.resume` |
| `paused`, reason blocked | The agent reported that a person is needed | Deal with it, then run `schedule.resume` |
| Agent has `paused: true` | Paused by hand, too many failures that day, or processes of a run that could not be ended for certain | Check `reason`. For a stuck process, restart the container. Then run `agent.resume` |
| `policy_blocked` | The schedule is over the current limits | Change the schedule or raise `limits` |
| `container_unavailable` | The container is not running | Run `docker start`; wake-ups then continue on their own. Events that arrived meanwhile are kept, and schedules with `catchup: latest` are repeated, both within 5 minutes. Without `catchup`, that time is lost. None of this uses up the daily limit |
| `start_failed` | The agent's `command` or `workdir` is wrong, so nothing was started | Correct it in `agents.yaml` and run `config.reload`, then `schedule.resume`. Events are kept |
| `STORE_FAILED` | The database cannot be written, often because the disk is full | Free some space. A schedule file is applied again on its own. For a command, the message says whether it took effect; repeat it if nothing was changed |
| `skipped: overlap` | The previous run has not finished | Use a longer interval |
| `skipped: queue_timeout` | The run waited too long for a free slot | Spread the schedules out, or give the lane more `slots` |
| `skipped: daily_limit` | The agent has used up its wake-ups for the day | Wait until tomorrow, or raise `max_runs_per_day` |
| `skipped`: `paused`, `disabled`, `tripped`, `policy_blocked`, `removed` or `event_changed` | The schedule was stopped or changed while the run was waiting or its guard was running | Nothing. Events are kept until the schedule listens to them again |
| `skipped: guard_false` | The guard found nothing to do | Nothing; this is normal |
| `scheduler is not reachable` | The scheduler is not running, or its data is elsewhere | Run `systemctl --user status wakron`, or set `WAKRON_DIR` |
| File not found or permission denied | The mounted folders are owned by root, or the UIDs differ | Check the owner of `agents/<id>/` and the `user` setting |

The scheduler's own log is in `journalctl --user -u wakron`.

## 8. Other ways to run the scheduler

### With Docker

The scheduler can run in a container too. Images are published for `amd64` and `arm64`:

```bash
docker pull ghcr.io/mesak/wakron:0.2.0
```

To build it yourself, run `docker build -t ghcr.io/mesak/wakron .` in the repository root.

[`examples/compose/`](../examples/compose/) starts the scheduler and a demo agent. Create `data` yourself first; otherwise Docker creates it owned by root:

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

### On a remote host

`deploy/push-host.sh HOST` builds Wakron from the repository, which needs Go, and installs it over SSH into `~/dockerFiles/wakron` on that host, as a systemd user service that starts at boot. First run `loginctl enable-linger` on the host and create `~/dockerFiles/wakron/data/config/agents.yaml`.

## 9. Maintenance

- **Start at boot**: run `loginctl enable-linger` once. The service then starts at boot and keeps running after you log out.
- **Stop**: run `systemctl --user stop wakron`, or send the scheduler `SIGTERM`. Running tasks continue, and the scheduler picks them up when it starts again.
- **Back up**: stop the scheduler, then copy the whole data folder, or at least `config/`, `agents/*/schedule/`, `agents/*/runs/` and `state/`. Without `runs/`, tasks that were still running are recorded as failed. Agents made by `wakron init` also need `setup/`, which holds their logins; keep the backup private.
- **Output is stored**: whatever the agent prints ends up in `state/` and in the agent's own `runs.json`, and so in your backups. Make sure it never prints keys.
- **Retention**: run records and output are kept for 30 days.
