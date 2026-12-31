# Wakron

[English](README.md) | 繁體中文

[![Tests](https://img.shields.io/github/actions/workflow/status/mesak/wakron/image.yml?branch=main&label=tests)](https://github.com/mesak/wakron/actions/workflows/image.yml) [![Release](https://img.shields.io/github/v/release/mesak/wakron)](https://github.com/mesak/wakron/releases/latest) [![License: MIT](https://img.shields.io/github/license/mesak/wakron)](LICENSE) [![Go](https://img.shields.io/github/go-mod/go-version/mesak/wakron)](go.mod)

**在容器外執行的 AI Agent 排程器。** Agent 自己決定何時醒來，你在它改不到的地方設上限。

https://github.com/user-attachments/assets/9b3bec01-220a-442b-a51b-711e5a82d880

<sub>40 秒影片（英文字幕）。配樂：[Nihilore](https://www.nihilore.com/)〈Eunoia〉，[CC BY 4.0](https://creativecommons.org/licenses/by/4.0/)，經剪輯並混入音效。</sub>

**狀態：早期版本**（2026 年 12 月），尚未用於正式環境。名稱來自 wake（叫醒）+ cron（排程），念作「WAKE-ron」。

## 兩個檔案，一條界線

<table>
<tr><th>Agent 的檔案，在容器內</th><th>你的檔案，在容器外</th></tr>
<tr><td>

```yaml
# schedules.yaml
version: 2
schedules:
  - id: morning-report
    name: 每日早報
    schedule: {cron: "0 8 * * *"}
    prompt: 整理昨天的 commit。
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
  subgraph host [主機]
    limits[agents.yaml<br>你設的上限] --> wakron[Wakron]
  end
  subgraph container [Agent 容器]
    agent[Claude Code、Codex<br>或自己的 Agent] -->|修改| file[schedules.yaml]
  end
  file -->|檢查後套用| wakron
  wakron -->|準時叫醒| agent
```

Agent 只需要一個掛載的資料夾，不必開網路連接埠、不必接 MCP，也不必掛 `docker.sock`。

## 快速上手

需要 Linux、Docker Engine 25 以上，以及能執行 `docker` 的使用者。

```bash
curl -fsSL https://raw.githubusercontent.com/mesak/wakron/main/install.sh | sh
wakron init
```

`wakron init` 會問你要用哪個 Agent、何時執行、做什麼，接著建好容器、請你登入，再試跑一次。選 `Demo` 就能先試玩，不用模型也不用帳號。

另有 [`.deb`、`.apk` 套件](docs/manual.zh-TW.md#1-安裝更新與移除)和 [Docker 映像](docs/manual.zh-TW.md#用-docker-執行)。

## 文件

| 看這份 | 用途 |
|---|---|
| **[快速上手](docs/quickstart.zh-TW.md)** | 讓每日任務跑起來，並學會修改。只有一頁 |
| **[詳細手冊](docs/manual.zh-TW.md)** | 查所有設定與指令、接自己的容器、排除問題 |
| [給 Agent 的說明](examples/claude-agent/CLAUDE.zh-TW.md) | 教任何 Agent 修改自己的排程 |

## 可以拿來做什麼

- **每天請 Claude Code 或 Codex 做事。** 早報、巡檢 repo、整理摘要。排程由你寫，不需要任何 Agent 框架。
- **當自製 AI 助理的時鐘。** Agent 自己安排後續（「兩小時後再回來看」），你的其他程式也能用事件叫醒它。聊天、記憶和工具由你決定。

## 為什麼用 Wakron？

**為什麼不用 cron 加 `docker exec`？** 只有一個固定任務時，那樣就夠了。但 Agent 沒辦法自己安排工作，而且中止 `docker exec` 後，容器裡的程式還會繼續跑。Wakron 時間到會結束整個任務，同一筆排程不會重疊執行，連續失敗的排程會自動停下。

**為什麼不用 Ofelia 這類 Docker 排程器？** 那類工具的任務由管理者寫。Wakron 讓 Agent 自己寫，而且不管它怎麼寫，你的上限都有效。

**為什麼不用內建排程的 Agent 框架？** 想要整套功能就用框架。Wakron 只是時鐘，任何能用指令啟動的 Agent 都能接。

你會得到：

- **寫錯不會停擺。** 整份檔案都正確才套用，否則沿用上一版。
- **沒事就不呼叫模型。** 可以先用一個小小的 `guard` 腳本檢查。
- **重啟很安全。** 排程器重啟時，執行中的任務會繼續，也不會重複執行。
- **錯過的任務可以補跑**，排程器或容器停機都適用。
- **很輕。** 常駐的只有一個小小的 Go 程式，管理兩個 Agent 時用不到 20 MB 記憶體。等待的是程式，不是模型。

## 目前的實測

2026 年 12 月在一台家用主機上：

- 每 5 分鐘一次的測試任務連跑 5 天：執行 1526 次，沒有遺漏或重複，最慢晚 0.2 秒。
- 真實的 Claude Code 任務，等用量額度重置後才執行：`guard` 每 5 分鐘檢查一次。前 20 小時叫醒 Agent 5 次，全部成功；另外 241 次檢查後跳過，沒有呼叫模型。

Wakron 不負責送出結果：由 Agent 用自己的工具送，或由你的程式用 `wakron runs.finished` 讀取（[做法](docs/manual.zh-TW.md#串接其他工具)）。

## 安全須知

- 不要把 `docker.sock` 或 `wakron.sock` 掛進 Agent 容器，否則 Agent 等於能控制主機。只有排程器自己的容器需要 `docker.sock`。
- `max_runs_per_day` 只限制喚醒次數，不是費用上限；費用要在模型供應商那邊設定。
- `guard` 指令由 Agent 自己寫。判定沒事的 `guard` 不計次數，但它執行時仍可能呼叫模型，每次最長 5 分鐘。
- Agent 能寫滿 `schedule/` 與 `runs/` 所在的硬碟，正式使用請放在有配額的檔案系統。

## 已知限制

單機執行，只能叫醒 Docker 容器裡的 Agent；任務失敗不會自動重試。時間到時容器沒在執行，設了 `catchup: latest` 就會補跑。通知、網頁介面與任務內容不屬於本專案，由 Agent 或外部程式負責。超過 9 小時的單次執行、Docker 重啟與主機重開機尚未驗證。

## 測試

```bash
test/run-unit.sh                                             # 規則與 30 天模擬，約 1 分鐘
go test -tags e2e -count=1 -parallel 10 ./test/e2e           # 真實容器場景，約 1 分鐘
test/run-image.sh                                            # 映像與 compose 範例
test/run-install.sh && test/run-packages.sh                  # 安裝腳本，以及 Debian、Ubuntu、Alpine 套件
test/run-init.sh                                             # wakron init：從安裝到試跑完成
test/run-follow.sh                                           # 持續取得結果的範例腳本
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

## 靈感來源

Wakron 的設計受 Meta 的個人 AI 助理 Muse 啟發：Agent 自己安排何時醒來，等待交給外面的程式。Wakron 是獨立專案，與 Meta 無關。

## 授權

[MIT](LICENSE)
