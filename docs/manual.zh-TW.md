# Wakron 操作手冊

[English](manual.md) | 繁體中文

給架設與管理 Wakron 的人看。還沒跑過的話，先照[快速上手](../README.zh-TW.md#快速上手)做一次。Agent 自己要看的是 [`CLAUDE.zh-TW.md`](../examples/claude-agent/CLAUDE.zh-TW.md)。

## 1. 接上自己的 Agent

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
| 放 Wakron 三個程式的資料夾（`~/.local/share/wakron/bin`；用套件安裝則是 `/usr/lib/wakron/bin`）；映像裡[已經有](../README.zh-TW.md#用-docker-執行)就不用掛 | `/schedule-bin` | 唯讀 |

**不要把 `docker.sock` 或 `wakron.sock` 掛進 Agent 容器**，否則 Agent 等於能控制主機。

### 喚醒指令

`agents.yaml` 的 `command` 是每次喚醒時執行的指令：

- 任務從 stdin 進來，stdout 是回報。
- 必須能無人操作，不能停下來等確認。
- 用結束碼回報：`0` 完成、`10` 沒事可做、`20` 需要人處理、其他為失敗。

很多 Agent CLI 不能自訂結束碼。範例的 [`agent-run`](../examples/claude-agent/agent-run) 會要求 Agent 在最後一行寫 `RESULT: done`、`RESULT: nothing` 或 `RESULT: blocked`，再轉成結束碼。這項要求要附在每次任務後面；只寫在規則檔，Agent 有時會忘記。

### 範例：Claude Code

```sh
cd examples/claude-agent
docker build -t wakron-claude .
claude setup-token      # 產生容器專用的 token
./save-token.sh         # 貼上 token，存到 ~/.config/wakron/claude.env
./up.sh                 # 啟動排程器與容器，資料在 ~/wakron-claude
```

- 要先用 `./build.sh` 編譯 Wakron。範例假設你的 UID 是 1000。
- 容器內的 Agent 讀得到這個 token。
- 預設用 Haiku，單次上限 0.5 美元。要調整，請在執行 `up.sh` 前把 `AGENT_MODEL`、`AGENT_MAX_USD` 寫進 token 檔。

用其他 Agent 時，把 `CLAUDE.zh-TW.md` 裡關於排程的部分放進它的規則檔，它才知道怎麼改排程。

金鑰放在容器環境，不要寫進 YAML。費用上限要在模型供應商那邊設定，Wakron 只限制喚醒次數。

## 2. 設定 `agents.yaml`

檔案在 `$WAKRON_DIR/config/agents.yaml`。改完執行 `wakron config.reload`；內容有錯會回報，並沿用舊設定。

| 欄位 | 必填 | 意思 |
|---|---|---|
| `id`、`container`、`command` | 是 | Agent 名稱、容器名稱、喚醒指令 |
| `user`、`workdir` | 否 | 執行指令的使用者與工作資料夾 |
| `timezone` | 否 | 預設 `Asia/Taipei` |
| `limits` | 否 | 見[預設值表格](../README.zh-TW.md#接上真實的-agent) |

最上層的 `max_concurrent` 是整台主機同時執行數，預設 8。

每 5 分鐘巡檢一次就是每天 288 次，遠超過 `max_runs_per_day` 預設的 48。請調高上限，或使用 `guard`：檢查後沒事就不計次數。

## 3. 指令

完整清單在 [README](../README.zh-TW.md#指令)。補充幾點：

- 值寫成 `名稱=@檔名` 會讀取檔案內容。
- `file.put` 的 `expected_sha256` 填 `file.get` 回傳的 `sha256`。期間檔案被改過會回 `CONFLICT`，重讀再改。Agent 還沒有排程檔時，填空值 `expected_sha256=`。
- 還原舊版：從 `file.history` 取出內容，再用 `file.put` 寫回。已過期的一次性排程（`at`）要先刪掉，否則會被拒絕。
- `runs.get` 只顯示最後 64 KiB 輸出；完整輸出（上限 `max_output_bytes`）在 `$WAKRON_DIR/state/outputs/<agent>/`。
- 指令的結束碼：`0` 成功、`1` 被拒絕、`2` 參數錯誤、`3` 連不上排程器。

## 4. 出問題時

先看 `schedules.list`：`errors` 是排程檔的錯誤，`state` 是每筆排程的狀態。

| 看到 | 原因 | 處理 |
|---|---|---|
| `errors` 有內容 | 檔案寫錯，仍在跑上一份有效版本 | 依行號修正 |
| `tripped` | 這筆排程連續失敗 | 查 `runs.list status=failure` 和 `status=timeout`，修好後 `schedule.resume` |
| `paused` 且原因是 blocked | Agent 回報需要人處理 | 處理後 `schedule.resume` |
| Agent `paused: true` | 人工暫停、當日失敗過多，或無法確認已結束的程序 | 看 `reason`；程序清不掉就重啟容器，再 `agent.resume` |
| `policy_blocked` | 超過目前上限 | 改排程或放寬 `limits` |
| `container_unavailable` | 容器沒在執行 | 執行 `docker start`，之後會自動繼續。停機期間收到的事件會保留，恢復後 5 分鐘內送達；都不計入每日上限 |
| `start_failed` | Agent 的 `command` 或 `workdir` 寫錯，指令沒有啟動 | 修正 `agents.yaml` 並執行 `config.reload`，再 `schedule.resume`。事件會保留 |
| `STORE_FAILED` | 資料庫寫不進去，常見原因是硬碟滿了 | 清出空間。排程檔會自動重新套用；指令的錯誤訊息會說明是否已生效；沒有生效就再執行一次 |
| `skipped: overlap` | 上一輪還沒跑完 | 拉長間隔 |
| `skipped`：`paused`、`disabled`、`tripped`、`policy_blocked`、`removed`、`event_changed` | 任務排隊或 guard 執行期間，排程被停用或修改 | 不用處理。事件會保留到該排程再次訂閱為止 |
| `skipped: guard_false` | 檢查後沒事 | 正常，不用處理 |
| 找不到檔案或沒有權限 | 掛載資料夾是 root 擁有，或 UID 不同 | 檢查 `agents/<id>/` 的擁有者與 `user` |

## 5. 維護

- **停止與更新**：對排程器送 `SIGTERM`。執行中的任務會繼續，排程器重新啟動後接回。
- **備份**：停止後備份整個資料目錄，或至少 `config/`、`agents/*/schedule/`、`agents/*/runs/`、`state/`。少了 `runs/`，還在執行的任務會被記成失敗。
- **輸出會保存**：Agent 印出的內容會存進 `state/` 和它自己的 `runs.json`，也會進到備份。別讓它印出金鑰。
- **保留期限**：紀錄與輸出都保留 30 天。
- **開機自動啟動**：見[裝成常駐服務](../README.zh-TW.md#裝成常駐服務)。
