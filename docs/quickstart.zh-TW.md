# Wakron 快速上手

[English](quickstart.md) | 繁體中文

只有一頁：讓 Claude Code 或 Codex 每天替你做一件事。你需要 Linux、Docker Engine 25 以上，以及 Claude 或 ChatGPT 帳號。

## 1. 安裝

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

## 2. 設定一個 Agent

```bash
wakron init
```

照著回答問題，要你登入時就登入，再讓它試跑一次。看到 `It works.` 和下次執行時間就完成了。

只想先看看？選 `Demo`，不用模型也不用帳號。

想在登出後繼續執行，執行一次這行：

```bash
loginctl enable-linger
```

## 3. 使用

下面以名稱 `claude` 為例，請換成你的 Agent 名稱。

| 想做的事 | 指令 |
|---|---|
| 看最近一次結果 | `wakron runs.list agent_id=claude limit=1` |
| 看下次執行時間 | `wakron schedules.list agent_id=claude` |
| 立即執行 | `wakron run.now agent_id=claude schedule_id=daily` |
| 停止 | `wakron agent.pause agent_id=claude` |
| 恢復 | `wakron agent.resume agent_id=claude` |

## 4. 改時間或任務

打開 `~/.local/share/wakron/data/agents/claude/schedule/schedules.yaml`：

```yaml
version: 2
schedules:
  - id: daily
    name: Daily job
    schedule: {cron: "0 8 * * *", catchup: latest, catchup_window: 6h}
    prompt: "整理 /workspace/my-project 昨天的 commit，寫成摘要。"
```

- **時間**：`0 8` 是 08:00；07:30 要寫成 `30 7`。
- **任務**：改 `prompt`。Agent 不記得上一次執行，所以要寫清楚檔案在哪、要交出什麼。

存檔後約 1 秒生效。寫錯了也沒關係，舊排程會繼續跑，用 `wakron schedules.list agent_id=claude` 可以看到錯誤。

Agent 只看得到自己資料夾裡的檔案：主機上是 `~/.local/share/wakron/data/setup/claude/workspace/`，在容器裡叫 `/workspace`。它需要的檔案請放在這裡。

## 接下來

其他內容都在[詳細手冊](manual.zh-TW.md)：更多排程寫法、事件、上限、接自己的容器、故障排除與移除。
