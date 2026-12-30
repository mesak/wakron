# Wakron quick start

English | [繁體中文](quickstart.zh-TW.md)

One page: have Claude Code or Codex do a job for you every day. You need Linux, Docker Engine 25 or later, and a Claude or ChatGPT account.

## 1. Install

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

## 2. Set up an agent

```bash
wakron init
```

Answer the questions, log in when it asks, and let it run the task once. It is ready when you see `It works.` and the time of the next run.

Only want to look around? Choose `Demo`. It uses no model and needs no account.

To keep Wakron running after you log out, run this once:

```bash
loginctl enable-linger
```

## 3. Use it

The commands below use the name `claude`. Put your agent's name there.

| To do this | Run |
|---|---|
| See the latest result | `wakron runs.list agent_id=claude limit=1` |
| See the next run | `wakron schedules.list agent_id=claude` |
| Run it now | `wakron run.now agent_id=claude schedule_id=daily` |
| Stop it | `wakron agent.pause agent_id=claude` |
| Start it again | `wakron agent.resume agent_id=claude` |

## 4. Change the time or the task

Open `~/.local/share/wakron/data/agents/claude/schedule/schedules.yaml`:

```yaml
version: 2
schedules:
  - id: daily
    name: Daily job
    schedule: {cron: "0 8 * * *", catchup: latest, catchup_window: 6h}
    prompt: "Summarize yesterday's commits in /workspace/my-project."
```

- **Time**: `0 8` is 08:00; 07:30 is `30 7`.
- **Task**: rewrite `prompt`. The agent remembers nothing from the last run, so say where the files are and what you want back.

Save the file. The change takes effect in about a second. If you make a mistake, the old schedule keeps running, and `wakron schedules.list agent_id=claude` shows the error.

The agent sees only the files in its own folder, `~/.local/share/wakron/data/setup/claude/workspace/`, which it knows as `/workspace`. Put what it needs there.

## Next

The [manual](manual.md) covers the rest: more schedules, events, limits, your own container, troubleshooting and removal.
