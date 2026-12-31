# Wakron

English | [繁體中文](README.zh-TW.md)

[![Tests](https://img.shields.io/github/actions/workflow/status/mesak/wakron/image.yml?branch=main&label=tests)](https://github.com/mesak/wakron/actions/workflows/image.yml) [![Release](https://img.shields.io/github/v/release/mesak/wakron)](https://github.com/mesak/wakron/releases/latest) [![License: MIT](https://img.shields.io/github/license/mesak/wakron)](LICENSE) [![Go](https://img.shields.io/github/go-mod/go-version/mesak/wakron)](go.mod)

**A scheduler for AI agents that runs outside their containers.** The agent decides when to wake up. You set the limits where it cannot change them.

https://github.com/user-attachments/assets/9b3bec01-220a-442b-a51b-711e5a82d880

<sub>40-second film. Music: "Eunoia" by [Nihilore](https://www.nihilore.com/), [CC BY 4.0](https://creativecommons.org/licenses/by/4.0/), shortened and mixed with sound effects.</sub>

**Status: early release** (December 2026). Not yet used in production. The name is *wake* + *cron*, pronounced "WAKE-ron".

## Two files, one boundary

<table>
<tr><th>The agent's file, inside its container</th><th>Your file, outside</th></tr>
<tr><td>

```yaml
# schedules.yaml
version: 2
schedules:
  - id: morning-report
    name: Morning report
    schedule: {cron: "0 8 * * *"}
    prompt: Summarize yesterday's commits.
```

</td><td>

```yaml
# agents.yaml
version: 2
agents:
  - id: claude
    container: wakron-claude
    command: [/usr/local/bin/agent-run]
    limits:
      max_runs_per_day: 12
```

</td></tr>
</table>

```mermaid
flowchart LR
  subgraph host [Host]
    limits[agents.yaml<br>your limits] --> wakron[Wakron]
  end
  subgraph container [Agent container]
    agent[Claude Code, Codex<br>or your own agent] -->|edits| file[schedules.yaml]
  end
  file -->|checked, then applied| wakron
  wakron -->|wakes on time| agent
```

The agent only needs a mounted folder: no network port, no MCP server and no `docker.sock`.

## Quick start

You need Linux, Docker Engine 25 or later, and a user that can run `docker`.

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
wakron init
```

`wakron init` asks which agent, when and what. It then builds the container, has you log in and runs the task once. Choose `Demo` to try it without a model or an account.

There are also [`.deb` and `.apk` packages](docs/manual.md#1-install-update-and-remove) and a [Docker image](docs/manual.md#with-docker).

## Documentation

| Read this | To |
|---|---|
| **[Quick start](docs/quickstart.md)** | Get a daily job running, and change it. One page |
| **[Manual](docs/manual.md)** | Look up every setting and command, connect your own container, fix problems |
| [Guide for the agent](examples/claude-agent/CLAUDE.md) | Teach any agent to edit its own schedule |

## What it is for

- **A daily job for Claude Code or Codex.** Morning reports, repository checks, summaries. You write the schedule and need no agent framework.
- **The clock of your own AI assistant.** The agent plans its own follow-ups ("look at this again in two hours"), and your other programs wake it with events. Chat, memory and tools are up to you.

## Why Wakron?

**Why not cron and `docker exec`?** That works for one fixed job. But the agent cannot plan its own work, and stopping `docker exec` leaves the program in the container running. Wakron stops the whole run at its time limit, never runs the same schedule twice at once, and stops a schedule that keeps failing.

**Why not a Docker job scheduler such as Ofelia?** There, the operator writes the jobs. Here the agent writes its own, and your limits hold whatever it writes.

**Why not an agent framework with a scheduler inside?** If you want the whole package, use one. Wakron is only the clock, and works with any agent you can start from a command line.

What you get:

- **A bad edit does not stop the schedule.** A file is applied only if all of it is valid. Otherwise the previous version stays active.
- **No model call when there is nothing to do.** A small `guard` script can check first.
- **Restarts are safe.** Running tasks continue while the scheduler restarts, and are not run twice.
- **Missed jobs can catch up** after the scheduler or the container was down.
- **It is light.** One small Go program keeps running, and used less than 20 MB of memory with two agents. The program does the waiting, not the model.

## Tested so far

On a home server in December 2026:

- A test job every 5 minutes for 5 days: 1526 runs, none missed or repeated, at most 0.2 seconds late.
- A real Claude Code job that waits for its usage limit to reset: a `guard` checks every 5 minutes. In the first 20 hours it woke the agent 5 times, all successful, and skipped 241 checks without calling the model.

Wakron does not deliver results. The agent sends them with its own tools, or your program reads them with `wakron runs.finished` ([how](docs/manual.md#connect-other-tools)).

## Security

- Never mount `docker.sock` or `wakron.sock` into an agent container. Either one would let the agent control the host. Only the scheduler's own container needs `docker.sock`.
- `max_runs_per_day` limits wake-ups, not cost. Set a spending limit with your model provider.
- The agent writes its own `guard` commands. A `guard` that finds nothing to do is not counted, although it may itself have called a model, for up to 5 minutes each time.
- An agent can fill the disk that holds `schedule/` and `runs/`. For production, use a file system with quotas.

## Known limits

Wakron runs on a single host, wakes only agents in Docker containers, and does not retry failed runs. If the container was not running at the scheduled time, `catchup: latest` makes up for it. Notifications, a web interface and the content of tasks are out of scope; the agent or other programs handle them. Runs longer than 9 hours, Docker restarts and host reboots have not been verified yet.

## Tests

```bash
test/run-unit.sh                                             # rules and a 30-day simulation, about 1 minute
go test -tags e2e -count=1 -parallel 10 ./test/e2e           # real containers, about 1 minute
test/run-image.sh                                            # the image and the compose example
test/run-install.sh && test/run-packages.sh                  # the installer, and the packages in Debian, Ubuntu and Alpine
test/run-init.sh                                             # wakron init, from installing to a finished run
test/run-follow.sh                                           # the example that follows results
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

## Inspiration

Wakron was inspired by Muse, Meta's personal AI assistant: the agent plans its own wake-ups, and a program outside it does the waiting. Wakron is an independent project and is not affiliated with Meta.

## License

[MIT](LICENSE)
