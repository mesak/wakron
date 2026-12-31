# Wakron 詳細手冊

[English](manual.md) | 繁體中文

架設與管理 Wakron 的完整說明。第一次用，請先看一頁的[快速上手](quickstart.zh-TW.md)。Agent 自己要看的是 [`CLAUDE.zh-TW.md`](../examples/claude-agent/CLAUDE.zh-TW.md)。

1. [安裝、更新與移除](#1-安裝更新與移除)
2. [用 `wakron init` 設定 Agent](#2-用-wakron-init-設定-agent)
3. [撰寫排程](#3-撰寫排程)
4. [在 `agents.yaml` 設定上限](#4-在-agentsyaml-設定上限)
5. [接上自己的容器](#5-接上自己的容器)
6. [指令](#6-指令)
7. [出問題時](#7-出問題時)
8. [排程器的其他執行方式](#8-排程器的其他執行方式)
9. [維護](#9-維護)

下文的 `$WAKRON_DIR` 是資料目錄。沒有另外設定時，就是 `~/.local/share/wakron/data`。

## 1. 安裝、更新與移除

主機需要 Linux 和 Docker Engine 25 以上，提供 `amd64` 與 `arm64` 兩種版本。你的使用者要能執行 `docker`。

### 任何 Linux

不需要 root：

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

腳本會核對檢查碼，再裝到 `~/.local/share/wakron/bin`，並在 `~/.local/bin` 建立 `wakron` 連結。想同時設成服務，把結尾改成 `| sh -s -- --service`；`wakron init` 需要時也會自己設好。

### Debian、Ubuntu

ARM 主機把 `amd64` 換成 `arm64`：

```bash
curl -fsSLO https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.deb
sudo apt install ./wakron_linux_amd64.deb
systemctl --user enable --now wakron
```

### Alpine

用 root 執行。套件不含 OpenRC 服務，要自己啟動 `wakron serve`：

```bash
wget https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.apk
apk add --allow-untrusted ./wakron_linux_amd64.apk
```

套件沒有簽章，所以要加 `--allow-untrusted`。

### 更新

用同樣的方式再裝一次，然後執行 `systemctl --user restart wakron`。執行中的任務不會中斷。

### 移除

先照[下面的步驟](#移除-agent)移除每個 Agent。用腳本安裝的，再執行：

```bash
systemctl --user disable --now wakron
rm ~/.config/systemd/user/wakron.service ~/.local/bin/wakron
rm -r ~/.local/share/wakron     # 排程、紀錄和 Agent 的登入資料也會一起刪除
```

## 2. 用 `wakron init` 設定 Agent

`wakron init` 會問你要用哪個 Agent、名稱、每天幾點執行、要做什麼，接著建好容器、啟動排程器、請你登入，再試跑一次。你原有的設定不會被覆蓋。中途停下來的話，用同一個名稱再執行一次就會接著做；換一個名稱則是新增另一個 Agent。

也可以事先用選項回答：

| 選項 | 意思 |
|---|---|
| `--agent 種類` | `claude`、`codex`、`demo`（不用模型）或 `custom`（只印出設定） |
| `--name 名稱` | 小寫英文、數字和單個連字號 |
| `--at HH:MM` | 每天幾點執行 |
| `--task 內容` | 要 Agent 做什麼 |
| `--run`／`--no-run` | 不詢問，直接試跑或不試跑 |

### 產生的檔案

都是一般檔案，放在 `$WAKRON_DIR`：

| 檔案 | 內容 |
|---|---|
| `agents/名稱/schedule/schedules.yaml` | 何時醒來、做什麼。Agent 也會改它，改完約 1 秒生效 |
| `config/agents.yaml` | 上限。改完執行 `wakron config.reload` |
| `setup/名稱/workspace/` | Agent 的工作資料夾，在容器裡是 `/workspace`，規則寫在 `CLAUDE.md` 或 `AGENTS.md` |
| `setup/名稱/agent.env` | 模型、金鑰等設定。改完執行 `setup/名稱/up.sh` |
| `setup/名稱/Dockerfile` | 容器裡的程式。改完執行 `setup/名稱/up.sh`；要更新 Agent 版本就執行 `setup/名稱/up.sh update`。容器裡有工作在進行時會拒絕，加 `--force` 會強制結束它。0.2.0 以前產生的 `up.sh` 沒有這項檢查，執行前請先確認沒有工作在進行 |

### Claude Code 與 Codex

- 每個 Agent 有自己的登入，放在 `setup/名稱/login`。不要和你自己的電腦共用登入：一邊更新後，另一邊可能會被登出。
- Agent 在自己的容器裡什麼都能做，包括讀取自己的登入資料和使用網路。只給它需要的檔案和金鑰。
- Claude Code 用 Haiku，單次上限 0.5 美元；Codex 用它的預設模型。要調整就改 `agent.env`。
- Claude Code 也可以不登入、改用 API 金鑰：把 `ANTHROPIC_API_KEY=...` 寫進 `agent.env`。
- 金鑰放在 `agent.env`，不要寫進 YAML。費用上限要在模型供應商那邊設定，Wakron 只限制喚醒次數。

### 移除 Agent

先從 `$WAKRON_DIR/config/agents.yaml` 刪掉它那一段。假設 Agent 叫 `demo`，再執行：

```bash
wakron config.reload
docker rm -f wakron-demo && docker rmi wakron-demo
rm -r ~/.local/share/wakron/data/{agents,setup}/demo
```

如果只有這一個 Agent，刪完後要留下 `agents: []`。

## 3. 撰寫排程

每個 Agent 有一份 `schedules.yaml`，你和 Agent 改的是同一份。整份檔案都正確才會套用，否則沿用上一版，錯誤可用 `schedules.list` 查看。

```yaml
version: 2
schedules:
  - id: morning-report
    name: 每日早報
    schedule: {cron: "0 8 * * 1-5", timezone: Asia/Taipei, catchup: latest}
    prompt: 整理 /workspace/notes 昨天的工作內容，存成 report.md。

  - id: inbox-check
    name: 收件匣巡檢
    schedule: {every: 10m}
    guard: {command: ["/schedule/guards/inbox.sh"]}
    prompt: 處理收件匣的新訊息。
```

### 排程欄位

| 欄位 | 必填 | 意思 |
|---|---|---|
| `id` | 是 | 3 到 64 個小寫英文、數字、`-` 或 `_`，同一份檔案內不能重複 |
| `name` | 是 | 最多 60 個字 |
| `schedule` | 是 | 何時執行，見下方 |
| `prompt` | 是 | 任務內容，最多 16 KiB。每次執行都從頭開始，所以要寫完整 |
| `enabled` | 否 | 設成 `false` 就停用 |
| `timeout` | 否 | 最長執行時間，例如 `20m`。沒寫就用 `default_timeout` |
| `lane` | 否 | `default`；超過 30 分鐘的任務用 `long` |
| `guard` | 否 | 先做一次便宜的檢查，再決定要不要叫醒 Agent |

### 何時執行

`schedule` 裡要寫下列其中一個，而且只能一個：

| 欄位 | 執行時機 | 範例 |
|---|---|---|
| `cron` | 固定時間：分、時、日、月、星期（`0` 是星期日） | `"30 7 * * 1-5"` |
| `every` | 固定間隔 | `2h` |
| `at` | 只執行一次，必須寫時差 | `"2030-01-15T15:00:00+08:00"` |
| `on` | 收到這個名稱的事件時 | `new-order` |

另外可以加上：

| 欄位 | 適用 | 意思 |
|---|---|---|
| `timezone` | `cron` | IANA 時區名稱，沒寫就用 Agent 的 `timezone` |
| `start_at`、`stop_at` | `cron`、`every` | 只在這個時間之後，或之前執行 |
| `catchup`、`catchup_window` | `cron`、`every`、`at` | 停機後怎麼補跑，見下方 |
| `debounce` | `on` | 等這麼久沒有新事件才執行，把一連串事件合併成一次 |

時間長度要寫單位：`30s`、`5m`、`2h`。

### 停機後補跑

排程器或容器停機時錯過的時間，預設不會補跑。需要補跑就這樣寫：

```yaml
schedule: {cron: "0 8 * * *", catchup: latest, catchup_window: 6h}
```

兩者都恢復後，若還在 `catchup_window` 內（預設 1 小時）就補跑一次，只補最近錯過的那次。`wakron init` 建立的每日任務已設好。暫停期間錯過的，或 Agent 已經啟動過的，都不補跑。

### 前置檢查（guard）

`guard` 是叫醒 Agent 之前，先在容器裡執行的指令，由結束碼決定下一步：

| 結束碼 | 結果 |
|---|---|
| `0` | 有事要做，叫醒 Agent。`guard` 印出的內容會附在任務後面，最多 16 KiB |
| `10` | 沒事，跳過，不計入每日次數 |
| 其他 | 檢查失敗，算一次失敗 |

執行時間上限是 15 秒，在 `command` 旁加上 `timeout` 最多可延長到 `5m`。腳本放在 `schedule/` 資料夾並設成可執行；只做檢查，不要改動任何東西。`run.now` 會略過 `guard`。

### 事件

你的其他程式也能叫醒 Agent：

```bash
wakron event.emit agent_id=demo event=new-order event_id=order-1 payload='{"id":1}'
```

每筆寫了 `on: new-order` 且啟用中的排程都會收到，事件內容附在任務後面。每個事件要有自己的 `event_id`：重送同一個不會重複執行，所以出錯時可以放心重送。`payload` 最大 64 KiB。

執行中或當日次數用完時收到的事件會先保留，之後一起送出。每筆排程最多保留 1000 個等待中的事件。

## 4. 在 `agents.yaml` 設定上限

檔案在 `$WAKRON_DIR/config/agents.yaml`，Agent 碰不到。改完執行 `wakron config.reload`；內容有錯會回報，並沿用舊設定。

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

| 欄位 | 必填 | 意思 |
|---|---|---|
| `id`、`container`、`command` | 是 | Agent 名稱、容器名稱、喚醒指令 |
| `user`、`workdir` | 否 | 執行指令的使用者與工作資料夾 |
| `timezone` | 否 | 預設 `Asia/Taipei` |
| `limits` | 否 | 見下方 |

最上層的 `max_concurrent` 是整台主機同時執行數，預設 8。

`limits` 沒寫就用預設值。`wakron init` 會把 `max_runs_per_day` 設成 12。

| 欄位 | 預設 | 意思 |
|---|---|---|
| `max_schedules` | 30 | 最多幾筆排程 |
| `min_interval` | 5m | 最短間隔，至少 1s |
| `max_runs_per_day` | 48 | 整個 Agent 每天最多喚醒次數 |
| `min_event_gap` | 10s | 事件喚醒的最短間隔 |
| `default_timeout` | 10m | 排程沒寫 `timeout` 時使用 |
| `lanes` | `default` 1 個、最長 30m；`long` 1 個、最長 12h | 執行通道：同時數與最長時間。這兩個通道沒寫的欄位沿用預設；自訂通道要同時寫 `slots` 和 `max_timeout` |
| `queue_timeout` | 10m | 排隊超過就跳過 |
| `stall_after` | 15m | 多久沒輸出就標示可能卡住，不會終止 |
| `max_output_bytes` | 10485760 | 每次保存的輸出上限 |
| `max_consecutive_failures` | 3 | 單筆連錯幾次就停 |
| `max_failures_per_day` | 10 | 整個 Agent 每天失敗幾次就暫停 |

- 每 5 分鐘巡檢一次就是每天 288 次，遠超過上限。請調高上限，或使用 [`guard`](#前置檢查guard)。
- `min_interval` 只管每筆重複排程自己的間隔，不會拉開一次性排程（`at`），也不會拉開同時到期的不同排程；這些只受 `max_runs_per_day` 限制。
- 用 `run.now` 執行的不計入每日次數。

## 5. 接上自己的容器

`wakron init --agent custom` 會印出自備容器需要的設定。[Claude Code](../examples/claude-agent/) 和 [Codex](../examples/codex-agent/) 的映像可以拿來改。

### 容器條件

- Linux 容器，一直開著，用 `--init` 啟動。
- 使用者 UID 與排程器相同。
- 先啟動排程器，因為掛載的資料夾由它建立。
- 有這四個掛載：

| 主機上 | 容器內 | 權限 |
|---|---|---|
| `$WAKRON_DIR/agents/<id>/schedule` | `/schedule` | 可寫 |
| `$WAKRON_DIR/agents/<id>/runs` | `/schedule-run` | 可寫 |
| `$WAKRON_DIR/agents/<id>/status` | `/schedule-status` | 唯讀 |
| 放 Wakron 三個程式的資料夾：`~/.local/share/wakron/bin`；用套件安裝則是 `/usr/lib/wakron/bin` | `/schedule-bin` | 唯讀 |

最後一項也可以不掛載，直接複製進映像：

```dockerfile
COPY --from=ghcr.io/mesak/wakron /schedule-bin /schedule-bin
```

**不要把 `docker.sock` 或 `wakron.sock` 掛進 Agent 容器**，否則 Agent 等於能控制主機。

### 喚醒指令

`agents.yaml` 的 `command` 是每次喚醒時執行的指令：

- 任務從 stdin 進來，stdout 是回報。
- 必須能無人操作，不能停下來等確認。
- 用結束碼回報：`0` 完成、`10` 沒事可做、`20` 需要人處理、其他為失敗。

很多 Agent CLI 就算沒做成，結束碼仍是 `0`，Claude Code 和 Codex 都是如此。範例的 [`agent-run`](../examples/claude-agent/agent-run) 會要求 Agent 在最後一行寫 `RESULT: done`、`RESULT: nothing` 或 `RESULT: blocked`，再轉成結束碼。這項要求要附在每次任務後面；只寫在規則檔，Agent 有時會忘記。

### 教 Agent 使用

[`CLAUDE.zh-TW.md`](../examples/claude-agent/CLAUDE.zh-TW.md) 說明 Agent 如何修改排程與回報結果，任何 Agent 都適用，複製到它自己的規則檔即可。

## 6. 指令

格式是 `wakron 方法 名稱=值`，回覆是 JSON。

| 想做的事 | 指令 |
|---|---|
| 看所有 Agent | `agents.list` |
| 看排程與下次時間 | `schedules.list agent_id=demo` |
| 看紀錄 | `runs.list agent_id=demo schedule_id=hello status=failure limit=20` |
| 持續取得所有結果 | `runs.finished after=120`，見[下方](#串接其他工具) |
| 看單次結果 | `runs.get agent_id=demo run_id=...` |
| 立即執行 | `run.now agent_id=demo schedule_id=hello` |
| 取消執行 | `run.cancel agent_id=demo run_id=...` |
| 送事件 | `event.emit agent_id=demo event=new-order event_id=order-1 payload='{"id":1}'` |
| 暫停／恢復 Agent | `agent.pause agent_id=demo`／`agent.resume agent_id=demo` |
| 暫停／恢復單筆 | `schedule.pause agent_id=demo schedule_id=hello`／`schedule.resume ...` |
| 讀排程檔 | `file.get agent_id=demo` |
| 寫排程檔 | `file.put agent_id=demo expected_sha256=... content=@new.yaml` |
| 看歷史版本 | `file.history agent_id=demo` |
| 重新載入設定 | `config.reload` |

- 值寫成 `名稱=@檔名` 會讀取檔案內容。
- `file.put` 的 `expected_sha256` 填 `file.get` 回傳的 `sha256`。期間檔案被改過會回 `CONFLICT`，重讀再改。Agent 還沒有排程檔時，填空值 `expected_sha256=`。
- 還原舊版：從 `file.history` 取出內容，再用 `file.put` 寫回。已過期的一次性排程（`at`）要先刪掉，否則會被拒絕。
- `runs.get` 只顯示最後 64 KiB 輸出，有省略時會標示 `output_truncated: true`；完整輸出（上限 `max_output_bytes`）在 `$WAKRON_DIR/state/outputs/<agent>/`。
- 指令的結束碼：`0` 成功、`1` 被拒絕、`2` 參數錯誤、`3` 連不上排程器。

### 串接其他工具

主機上的任何程式都能和 Wakron 合作，例如終端機管理工具、聊天機器人或腳本。執行 `wakron`，或送一行 JSON 到 `$WAKRON_DIR/run/wakron.sock` 即可。Agent 的容器兩者都不需要，也不可以把這個 socket 交給它。

**叫醒 Agent**：送 `event.emit`。排程暫停或停用時，回覆會有 `held`：事件會保留，但要等你恢復排程才會叫醒 Agent。

**取得結果**：第一次執行 `runs.finished` 不帶 `after`，回覆的 `next` 是目前位置。之後每次把上次的 `next` 填進 `after=`，就會依存入順序拿到這段期間所有 Agent 完成的執行。可用 `agent_id`、`schedule_id`、`status`、`limit` 縮小範圍。程式中斷後，從上次存下的位置繼續問即可。執行紀錄保留 30 天：回覆有 `missed: true` 時，表示有些結果還沒讀到就已刪除。

[`follow-results.sh`](../examples/follow-results.sh) 已經寫好這個流程，會把每筆結果交給你的指令：

```bash
FILTER='status=blocked' ./follow-results.sh ./my-notify
```

要同時執行好幾份，每份都要指定自己的 `POSITION_FILE`。

`output` 一定保留結尾，所以請 Agent 把接手的人需要知道的事寫在最後。這是 Agent 寫的文字，不要當成指令執行。

**進容器接手**：只暫停卡住的那筆排程不夠，因為同一個 Agent 的其他排程共用資料夾和登入：

1. 執行 `wakron agent.pause agent_id=demo`。正在執行的任務會繼續跑完。
2. 等 `agents.list` 顯示 `active_runs: 0`。
3. 進容器處理，例如 `docker exec -it wakron-demo sh`。Wakron 不會結束你在裡面開的程式。
4. 執行 `wakron agent.resume agent_id=demo`；原本卡住的排程再執行 `schedule.resume`。

### 執行狀態

| 狀態 | 意思 |
|---|---|
| `queued`、`running` | 排隊中、執行中 |
| `success` | 完成 |
| `no_op` | Agent 看過了，沒事可做 |
| `blocked` | 需要人處理，排程已暫停 |
| `failure`、`timeout` | 失敗或超時，不會自動重試 |
| `skipped` | 沒有執行，原因看 `reason` |
| `cancelled` | 被 `run.cancel` 取消 |
| `interrupted` | 執行期間容器重新啟動 |

## 7. 出問題時

先看 `schedules.list`：`errors` 是排程檔的錯誤，`state` 是每筆排程的狀態。

| 看到 | 原因 | 處理 |
|---|---|---|
| `errors` 有內容 | 檔案寫錯，仍在跑上一份有效版本 | 依行號修正 |
| `tripped` | 這筆排程連續失敗 | 查 `runs.list status=failure` 和 `status=timeout`，修好後 `schedule.resume` |
| `paused` 且原因是 blocked | Agent 回報需要人處理 | 處理後 `schedule.resume` |
| Agent `paused: true` | 人工暫停、當日失敗過多，或無法確認已結束的程序 | 看 `reason`；程序清不掉就重啟容器，再 `agent.resume` |
| `policy_blocked` | 超過目前上限 | 改排程或放寬 `limits` |
| `container_unavailable` | 容器沒在執行 | 執行 `docker start`，之後會自動繼續。停機期間收到的事件會保留，設了 `catchup: latest` 的排程會補跑，都在恢復後 5 分鐘內進行；沒設 `catchup` 的那次就錯過了；都不計入每日上限 |
| `start_failed` | Agent 的 `command` 或 `workdir` 寫錯，指令沒有啟動 | 修正 `agents.yaml` 並執行 `config.reload`，再 `schedule.resume`。事件會保留 |
| `STORE_FAILED` | 資料庫寫不進去，常見原因是硬碟滿了 | 清出空間。排程檔會自動重新套用；指令的錯誤訊息會說明是否已生效；沒有生效就再執行一次 |
| `skipped: overlap` | 上一輪還沒跑完 | 拉長間隔 |
| `skipped: queue_timeout` | 排隊太久，一直沒有空位 | 錯開排程時間，或增加該通道的 `slots` |
| `skipped: daily_limit` | 當日喚醒次數已用完 | 等隔天，或調高 `max_runs_per_day` |
| `skipped`：`paused`、`disabled`、`tripped`、`policy_blocked`、`removed`、`event_changed` | 任務排隊或 guard 執行期間，排程被停用或修改 | 不用處理。事件會保留到該排程再次訂閱為止 |
| `skipped: guard_false` | 檢查後沒事 | 正常，不用處理 |
| `scheduler is not reachable` | 排程器沒在執行，或資料目錄不在預設位置 | 執行 `systemctl --user status wakron`，或設定 `WAKRON_DIR` |
| 找不到檔案或沒有權限 | 掛載資料夾是 root 擁有，或 UID 不同 | 檢查 `agents/<id>/` 的擁有者與 `user` |

排程器自己的紀錄用 `journalctl --user -u wakron` 查看。

## 8. 排程器的其他執行方式

### 用 Docker 執行

排程器也可以放在容器裡執行，已發布 `amd64` 與 `arm64` 映像：

```bash
docker pull ghcr.io/mesak/wakron:0.2.0
```

要自行建立的話，在 repo 根目錄執行 `docker build -t ghcr.io/mesak/wakron .`。

[`examples/compose/`](../examples/compose/) 會啟動排程器和一個示範 Agent。`data` 要自己先建好，否則 Docker 會建成 root 擁有：

```bash
cd examples/compose
mkdir -p data
printf 'UID_GID=%s:%s\nDOCKER_GID=%s\n' "$(id -u)" "$(id -g)" "$(stat -c %g /var/run/docker.sock)" > .env
docker compose up -d
docker compose exec wakron wakron agents.list
```

接著像 Agent 那樣寫一份排程：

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

其他指令的執行方式和上面的 `agents.list` 一樣。要清掉示範，執行 `docker compose down` 再刪除 `data`。

### 裝到遠端主機

`deploy/push-host.sh 主機` 會從 repo 編譯（需要 Go），再用 SSH 裝到遠端的 `~/dockerFiles/wakron`，並設成開機自動啟動的 systemd 使用者服務。主機要先執行過 `loginctl enable-linger`，並放好 `~/dockerFiles/wakron/data/config/agents.yaml`。

## 9. 維護

- **開機自動啟動**：執行一次 `loginctl enable-linger`，服務就會在開機時啟動，登出後也繼續執行。
- **停止**：執行 `systemctl --user stop wakron`，或對排程器送 `SIGTERM`。執行中的任務會繼續，排程器重新啟動後接回。
- **備份**：停止後備份整個資料目錄，或至少 `config/`、`agents/*/schedule/`、`agents/*/runs/`、`state/`。少了 `runs/`，還在執行的任務會被記成失敗。用 `wakron init` 建立的 Agent 還要備份 `setup/`，裡面有登入資料，備份要妥善保管。
- **輸出會保存**：Agent 印出的內容會存進 `state/` 和它自己的 `runs.json`，也會進到備份。別讓它印出金鑰。
- **保留期限**：紀錄與輸出都保留 30 天。
