# Wakron

[English](README.md) | 繁體中文

在容器外獨立運作的 Agent 排程服務。名稱來自 wake（叫醒）+ cron（排程），念作「WAKE-ron」。Agent 直接改自己的 `schedules.yaml`，排程器驗證、計時，再用 Docker 喚醒它。

**狀態：早期版本**，尚未用於正式環境。

https://github.com/user-attachments/assets/9b3bec01-220a-442b-a51b-711e5a82d880

<sub>40 秒影片（英文字幕）。配樂：[Nihilore](https://www.nihilore.com/)〈Eunoia〉，[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)，經剪輯並混入音效。</sub>

- **Agent 自己安排何時醒來**：固定時間、間隔、單次預約，或外部事件。
- **管理者設定上限**：最短間隔、每日次數、執行時間與失敗熔斷都放在 Agent 碰不到的檔案。
- **寫錯不會停擺**：整份檔案驗證通過才套用，否則沿用上一版。
- **排程器重啟不影響執行中的任務**：重啟後接回，不重複執行。

## 可以拿來做什麼

- **每天自動請 Agent 做事。** 把 Wakron 裝成服務，排程由你自己寫。不需要任何 Agent 框架，只要一個容器，裡面有 Claude Code、Codex 這類可用指令執行的 Agent。例如每天早上寄報告：

  ```yaml
  version: 2
  schedules:
    - id: morning-report
      name: 每日早報
      schedule: {cron: "0 8 * * *", timezone: Asia/Taipei}
      prompt: 整理昨天的銷售數字，把摘要寄給我。
  ```

- **當成自製 AI 助理的一部分。** Agent 自己安排後續工作，你的其他程式也能用事件叫醒它。Wakron 只負責時鐘，聊天、記憶和工具由你決定。

Wakron 不負責送出結果：由 Agent 用自己的工具送，或由你的程式用 `wakron runs.list` 讀取。

## 安裝

主機需要 Linux 和 Docker Engine 25 以上，提供 `amd64` 與 `arm64` 兩種版本。

**任何 Linux**，不需要 root：

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
```

腳本會核對檢查碼，再裝到 `~/.local/share/wakron/bin`，並在 `~/.local/bin` 建立 `wakron` 連結。要更新就再執行一次。想同時設成服務，把結尾改成 `| sh -s -- --service`。

**Debian、Ubuntu**（ARM 主機把 `amd64` 換成 `arm64`）：

```bash
curl -fsSLO https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.deb
sudo apt install ./wakron_linux_amd64.deb
systemctl --user enable --now wakron
```

**Alpine**（用 root 執行）。套件不含 OpenRC 服務，要自己啟動 `wakron serve`：

```bash
wget https://github.com/mesak/wakron/releases/latest/download/wakron_linux_amd64.apk
apk add --allow-untrusted ./wakron_linux_amd64.apk
```

套件沒有簽章，所以要加 `--allow-untrusted`。以服務執行時，資料放在 `~/.local/share/wakron/data`；想在登出後繼續執行，請執行 `loginctl enable-linger`。

## 快速上手

目前使用者要能執行 `docker`。之後一個指令就能設好一個 Agent：

```bash
wakron init
```

它會問你要用哪個 Agent、每天幾點執行、要做什麼，接著建好容器、啟動排程器、請你登入，再試跑一次。你原有的設定不會被覆蓋。中途停下來的話，用同一個名稱再執行一次就會接著做。

想先看看的話，用試玩版。它只會重複任務內容，不花模型額度：

```bash
wakron init --agent demo --name demo --at 08:00 --task "說早安" --run
wakron runs.list agent_id=demo limit=3
```

要移除試玩版，先從 `~/.local/share/wakron/data/config/agents.yaml` 刪掉它那一段，再執行：

```bash
wakron config.reload
docker rm -f wakron-demo && docker rmi wakron-demo
rm -r ~/.local/share/wakron/data/{agents,setup}/demo
```

## 修改 Agent 的工作

`init` 產生的都是一般檔案，放在 `~/.local/share/wakron/data`：

| 檔案 | 內容 |
|---|---|
| `agents/名稱/schedule/schedules.yaml` | 何時醒來、做什麼。Agent 也會改它，改完約 1 秒生效 |
| `config/agents.yaml` | 上限。改完執行 `wakron config.reload` |
| `setup/名稱/workspace/` | Agent 的工作資料夾，規則寫在 `CLAUDE.md` 或 `AGENTS.md` |
| `setup/名稱/agent.env` | 模型等設定。改完執行 `setup/名稱/up.sh` |
| `setup/名稱/Dockerfile` | 容器裡的程式。改完執行 `setup/名稱/up.sh`；要更新 Agent 版本就執行 `setup/名稱/up.sh update` |

Agent 在自己的容器裡什麼都能做，包括讀取自己的登入資料和使用網路。只給它需要的檔案和金鑰。

## 接上其他 Agent

`wakron init --agent custom` 會印出自備容器需要的設定。[Claude Code](examples/claude-agent/) 和 [Codex](examples/codex-agent/) 的映像可以拿來改。[`CLAUDE.md`](examples/claude-agent/CLAUDE.md)（英文；[中文版](examples/claude-agent/CLAUDE.zh-TW.md)）說明 Agent 如何修改排程與回報結果，任何 Agent 都適用。

`agents.yaml` 的 `command` 是每次喚醒時執行的指令：任務從 stdin 進來，stdout 是回報，結束碼 `0` 完成、`10` 沒事可做、`20` 需要人處理、其他為失敗。

有些 CLI 就算 Agent 沒做成，結束碼仍是 `0`，Claude Code 和 Codex 都是如此。請用小腳本呼叫，把 Agent 的回答轉成結束碼，寫法見範例的 [`agent-run`](examples/claude-agent/agent-run)。

`limits` 沒寫就用預設值：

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

容器條件、故障排除與維護見[操作手冊](docs/manual.zh-TW.md)。

## 指令

格式是 `wakron 方法 名稱=值`。資料不在 `~/.local/share/wakron/data` 時，要先設好 `WAKRON_DIR`。

| 想做的事 | 指令 |
|---|---|
| 看所有 Agent | `agents.list` |
| 看排程與下次時間 | `schedules.list agent_id=demo` |
| 看紀錄 | `runs.list agent_id=demo schedule_id=hello status=failure limit=20` |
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

## 裝成常駐服務

`deploy/push-host.sh 主機` 會用 SSH 把程式裝到遠端的 `~/dockerFiles/wakron`，並設成開機自動啟動的 systemd 使用者服務。主機要先執行過 `loginctl enable-linger`，並放好 `~/dockerFiles/wakron/data/config/agents.yaml`。

## 用 Docker 執行

排程器也可以放在容器裡執行，不必安裝 Go。已發布 `amd64` 與 `arm64` 映像：

```bash
docker pull ghcr.io/mesak/wakron:0.2.0
```

要自行建立的話，在 repo 根目錄執行 `docker build -t ghcr.io/mesak/wakron .`。

[`examples/compose/`](examples/compose/) 會啟動排程器和一個示範 Agent：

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

`data` 要自己先建好，否則 Docker 會建成 root 擁有。自己的 Agent 映像只要加一行，就有驗證器和執行監督程式，不必再掛載 `/schedule-bin`：

```dockerfile
COPY --from=ghcr.io/mesak/wakron /schedule-bin /schedule-bin
```

## 安全須知

- 不要把 `docker.sock` 或 `wakron.sock` 掛進 Agent 容器，否則 Agent 等於能控制主機。只有排程器自己的容器需要 `docker.sock`。
- `max_runs_per_day` 只限制喚醒次數，不是費用上限；費用要在模型供應商那邊設定。
- `guard` 指令由 Agent 自己寫。判定沒事的 `guard` 不計次數，但它執行時仍可能呼叫模型，每次最長 5 分鐘。
- Agent 能寫滿 `schedule/` 與 `runs/` 所在的硬碟，正式使用請放在有配額的檔案系統。

## 已知限制

單機執行；任務失敗不會自動重試。時間到時容器沒在執行，設了 `catchup: latest` 就會補跑。通知、網頁介面與任務內容不屬於本專案，由 Agent 或外部程式負責。超過 9 小時的單次執行、Docker 重啟與主機重開機尚未驗證。

## 測試

```bash
test/run-unit.sh                                             # 規則與 30 天模擬，約 1 分鐘
go test -tags e2e -count=1 -parallel 10 ./test/e2e           # 真實容器場景，約 1 分鐘
test/run-image.sh                                            # 映像與 compose 範例
test/run-install.sh && test/run-packages.sh                  # 安裝腳本，以及 Debian、Ubuntu、Alpine 套件
test/run-init.sh                                             # wakron init：從安裝到試跑完成
SOAK=15m go test -tags e2e -count=1 -timeout 40m -run TestSoak ./test/e2e
```

容器測試只建立並刪除名稱以 `wrtest` 開頭的容器；映像測試使用 `wakron-compose-demo`。

## 結構

| 位置 | 內容 |
|---|---|
| `internal/spec` | YAML 規則；排程器與 `wakron-check` 共用 |
| `internal/engine` | 觸發、排隊、熔斷、事件、容器執行 |
| `internal/store` | SQLite |
| `internal/docker` | Docker Engine API（只用 exec 相關功能） |
| `internal/api` | Unix socket |
| `cmd/wakron-exec` | 容器內的執行監督 |

## 授權

[MIT](LICENSE)
