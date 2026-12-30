# Wakron operations manual

English | [繁體中文](manual.zh-TW.md)

For the person who sets up and runs Wakron. If you have not run it yet, start with the [quick start](../README.md#quick-start). The agent itself needs [`CLAUDE.md`](../examples/claude-agent/CLAUDE.md) instead.

## 1. Connect your agent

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
| the folder with the three Wakron programs (`~/.local/share/wakron/bin`, or `/usr/lib/wakron/bin` from a package), unless your image [already contains it](../README.md#run-with-docker) | `/schedule-bin` | read-only |

**Never mount `docker.sock` or `wakron.sock` into an agent container.** Either one would let the agent control the host.

### The wake-up command

`command` in `agents.yaml` runs at each wake-up:

- The task arrives on stdin; the report goes to stdout.
- It must run unattended and never stop to ask for confirmation.
- The exit code gives the outcome: `0` done, `10` nothing to do, `20` a person is needed, anything else is a failure.

Many agent CLIs cannot choose their exit code. The example wrapper [`agent-run`](../examples/claude-agent/agent-run) asks the agent to end with `RESULT: done`, `RESULT: nothing` or `RESULT: blocked`, then turns that line into an exit code. Repeat the request after every task: when it is only in the rules file, agents sometimes forget it.

### Claude Code and Codex

`wakron init` sets up both. See the [README](../README.md#change-what-the-agent-does) for the files it makes.

- Each agent has its own login, in `setup/NAME/login`. The agent in the container can read it. Do not share a login with your own computer: when one of them renews it, the other may be logged out.
- Claude Code uses Haiku and at most 0.50 USD per run; Codex uses its default model. Change this in `setup/NAME/agent.env`, then run `setup/NAME/up.sh`.
- Claude Code can use an API key instead of a login: put `ANTHROPIC_API_KEY=...` in `agent.env`.
- The rules file in `workspace/` tells the agent how to edit its schedule. For another agent, copy that part to its own rules file.

Keep keys in the container's environment, never in the YAML. Set a spending limit with your model provider; Wakron only limits the number of wake-ups.

## 2. Configure `agents.yaml`

The file is `$WAKRON_DIR/config/agents.yaml`. After a change, run `wakron config.reload`. If the file has an error, the command reports it and the old configuration stays active.

| Field | Required | Meaning |
|---|---|---|
| `id`, `container`, `command` | yes | Agent name, container name, wake-up command |
| `user`, `workdir` | no | User and working folder for the command |
| `timezone` | no | Default `Asia/Taipei` |
| `limits` | no | See the [table of defaults](../README.md#connect-another-agent) |

The top-level `max_concurrent` limits how many runs the whole host does at once. The default is 8.

A check every 5 minutes is 288 wake-ups a day, well above the default `max_runs_per_day` of 48. Raise the limit, or use a `guard`: when it finds nothing to do, the run does not count.

`min_interval` applies to each repeating schedule by itself. It does not space out one-time (`at`) schedules, or different schedules that are due at the same moment; only `max_runs_per_day` limits those.

A schedule that should still run after an outage needs `catchup: latest`:

```yaml
schedule: {cron: "0 8 * * *", catchup: latest, catchup_window: 6h}
```

It then runs once when the scheduler or the container is back, if that is within `catchup_window` (default 1h). Only the latest missed time is made up for. `wakron init` sets this for the daily job. Nothing is made up for after a pause, or once the agent has been started.

## 3. Commands

The [README](../README.md#commands) lists every command. Also useful to know:

- `name=@file` reads the value from a file.
- For `file.put`, set `expected_sha256` to the `sha256` that `file.get` returned. If the file has changed since then you get `CONFLICT`; read it again and redo the edit. For an agent that has no schedule file yet, use an empty `expected_sha256=`.
- To restore an earlier version, take its content from `file.history` and write it back with `file.put`. Remove one-time (`at`) schedules that have passed, or the file is refused.
- `runs.get` shows the last 64 KiB of the output. The full output, up to `max_output_bytes`, is in `$WAKRON_DIR/state/outputs/<agent>/`.
- The CLI exits with `0` for success, `1` if the request was refused, `2` for bad arguments, and `3` if it cannot reach the scheduler.

## 4. Troubleshooting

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
| `skipped`: `paused`, `disabled`, `tripped`, `policy_blocked`, `removed` or `event_changed` | The schedule was stopped or changed while the run was waiting or its guard was running | Nothing. Events are kept until the schedule listens to them again |
| `skipped: guard_false` | The guard found nothing to do | Nothing; this is normal |
| File not found or permission denied | The mounted folders are owned by root, or the UIDs differ | Check the owner of `agents/<id>/` and the `user` setting |

## 5. Maintenance

- **Stop or update**: send the scheduler `SIGTERM`. Running tasks continue, and the scheduler picks them up when it starts again.
- **Back up**: stop the scheduler, then copy the whole data folder, or at least `config/`, `agents/*/schedule/`, `agents/*/runs/` and `state/`. Without `runs/`, tasks that were still running are recorded as failed.
- **Output is stored**: whatever the agent prints ends up in `state/` and in the agent's own `runs.json`, and so in your backups. Make sure it never prints keys.
- **Retention**: run records and output are kept for 30 days.
- **Start at boot**: see [Run as a service](../README.md#run-as-a-service).
