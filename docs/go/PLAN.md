# Go 版重寫計畫

把 Windows 的 .NET 版（`src/`，C#）整套改成 Go，在 macOS 與 Linux 上跑。介面網頁（`web/`）原封不動沿用。
**C# 原始碼就是規格**：每個功能照 C# 版的行為移植（含註解裡記的實測結果與踩過的坑），協定見 `docs/web-protocol.md`、`docs/sync-protocol.md`。

## 架構：一支程式、幾個子指令

| 子指令 | 對應 C# | 作用 |
|---|---|---|
| `myriagent agent` | `src/Myriagent`（桌面 app 的中樞，去掉視窗） | 每台電腦常駐：執行 Claude／Codex／agy／Grok CLI、帳戶、對話、排程…；在 127.0.0.1 提供介面網頁＋`/ws` |
| `myriagent hub` | `src/MyriagentHub` | 多台電腦同步、手機與瀏覽器的網頁版、配對、協作人、發佈新版 |
| `myriagent desk` | `src/MyriagentDeskService` | 遠端桌面的鎖定畫面支援（macOS：LaunchDaemon＋登入視窗的 LaunchAgent） |
| `myriagent remote` | `src/MyriagentRemote` | 對話裡的代理到其他電腦執行指令 |
| `myriagent schedule` | `src/MyriagentSchedule` | 對話裡的代理設定定時訊息 |

Mac 另有一層很薄的視窗程式（WKWebView 開 agent 的網址）；Linux 用瀏覽器。

## 程式碼的慣例（平行開發時一定要遵守）

- `internal/agent`：中樞。狀態全在 `Hub`（`h.mu` 保護）；送給網頁一律經 `h.sendTo`／`h.broadcast`／`h.sendToOpen`，
  串流中的變更以 `c.touch(item)`、`c.changed()` 標記，`flushLoop` 每 50 ms 合併送出。
- **新功能放新檔案**，盡量不改共用檔案：
  - 網頁的新指令：在自己的檔案 `func init() { registerCommand("cmd", func(h, v, c, msg) {...}) }`
  - `init` 訊息要多帶的欄位：`registerInitField("key", func(h, v) any {...})`
  - 中樞建好後要跑的背景工作：`registerStartHook(func(h *Hub) {...})`
  - 一種代理 CLI：實作 `Provider`（`provider.go`），`registerProvider("Codex", codexProvider{})`；
    程序狀態放 `c.proc`（自己的型別），不要在 `Conv` 加一堆欄位
- **同步與 hub 的擴充點（第二波；一律在自己檔案的 `init()` 登記，不改共用檔案，登記表執行期唯讀）**
  （Go 的同步線路是自己的 call/msg 通道，不是 C# 的 SignalR／outbox；C# 檔案只當行為規格）：
  - `internal/syncproto`：指令型錄寫在自己的 `catalog_<套件>.go`（`RegisterCommand(name, spec)`，或 `init()` 直接寫 `catalog`）；
    欄位種類 `fBool／fDeviceID／fRequestID／fUploads／fLogicalAccount／fTextN／fEnumOpt／fCustom`（新種類只加在 iota 最後面）；
    `RegisterOutputs(cmd, types...)` 登記 CommandOutput 允許的 message.type；`RegisterFeature("xfer1")` 登記功能旗標（Hello 兩邊都帶，`Features()` 取）。
  - `internal/agent`（`seams.go`）：`registerSyncMsg`（hub→電腦的 msg）、`registerSyncOnline`（連上後的初始上傳）、
    `registerRemoteExec`（RouteDevice 指令自己的執行者，不要求 accountId、不走 `h.handle`）、`registerWireItemHook`（上傳項目改寫）、
    `registerPublishFilter`（對話同步政策：不送／只送中繼資料）、`syncLogicalIDOf`（本機帳戶→邏輯帳戶 id）、
    `registerDeleteHook`（刪對話前，回 true＝自己處理資料夾）、`registerCommandInterceptor`（網頁指令分派前攔截）。
  - `internal/hubserver`（`seams.go`）：`registerBrowserCmd`、`registerDeviceCall`、`registerRoute`、`registerSchema`、`registerBrowserInit`、
    `registerProvenHook`／`registerGoneHook`、`registerGatewayTick`、`registerOutputRewriter`；持鎖情況寫在各函式的註解。
  - **資料庫結構**：只用 `registerSchema` 加 `CREATE … IF NOT EXISTS`；`schemaVersion` 在第二波只由 W2-0 改成 2 一次，其他套件不要動。
  - **側存檔而不是加欄位**：帳戶連結放 `sync/account-links.json`、對話政策放 `sync/policies.json`，不要往 `Account`／`Meta` 加欄位。
  - **測試名稱避免撞名**：各包新增的頂層輔助函式與型別加自己的前綴（例如 `mediaProvenDevice`）；跨包共用的才放共同測試檔。獨立 worktree 通過不代表整合後沒有名稱衝突。
  - **整合測試**：每個套件自己的 `*_e2e_test.go`，重用 `sync_e2e_helpers_test.go`（`newOwner`、`pairAgent`、`browser.cmd/wait`），不要往 `TestSyncEndToEnd` 後面加。
- 送給網頁的資料形狀在 `types.go`（照 web-protocol 第三節）；缺的欄位補在那裡。
- 文字一律繁體中文（註解、給使用者看的訊息），風格同既有的 C#／Go 檔案。
- **測試**：每個功能都要有測試。CLI 用「假 CLI」測：測試執行檔在 `MYRIAGENT_FAKE_CLI=<名稱>` 時扮演那個 CLI
  （`internal/agent/fakecli_test.go` 的 `TestMain`），中樞照常以子程序啟動它。關鍵的修正要做變異測試（故意改壞看測試會不會紅）。
- 只用 Go 標準函式庫＋必要的小套件（目前：coder/websocket、goldmark）；不要 cgo（要能 `CGO_ENABLED=0` 交叉編譯）。
  macOS 的系統呼叫用 `golang.org/x/sys/unix` 或 `syscall`；需要 Objective-C 的（視窗、螢幕擷取）放在 Mac 視窗程式或 desk 的 Swift 小程式裡。
- `go vet ./...`、`go test -race ./...` 要過；CI 在 Linux 與 macOS 都跑（`.github/workflows/go.yml`）。

## 2026-12-10 接續狀態

### 2026-12-11 Hub 指令全部顯示過期

全裝置套用結果（使用者授權「全部套用」「每一台都要套用」）：
- M5MacBook 與 iMac：執行中版本 `eba1b85`，同步 `online`。
- G8KEVIN：執行中版本 `1a028dc-win`，同步 `online`。以 `eba1b85` 加入原有 Windows 平台支援提交 `b5b6039`；未修改別人的 `win-agent` worktree。
- Windows 已核對傳輸 SHA-256，原生 `TestServerClockBounds` 通過；整合後的同步／時鐘 race 與 vet 在 Mac 通過。agent 的原生 Windows 測試編譯仍受既有 Unix 專用測試限制，未宣稱整套 Windows 測試通過。
- iMac 舊 app／資料備份在 `~/Library/Application Support/Myriagent/updates/update-eba1b85`；Windows 在 `C:\Users\kevin\remote\updates\clock-1a028dc-final`，沿用 `\RemoteSvc\myriagent` 工作重新啟動。
- 三台皆由本機 WebSocket 讀取實際版本及同步狀態，Hub 名冊也確認全部在線。核對收據在 M5 `dist/update-eba1b85/fleet-status.json`；Hub 本身不需改版。

- 正式 Mac 的 `sync/remote-audit.log` 確認指令因「伺服器時間推算不可用」被拒：Hello 時間校準十二小時到期，但同步連線未重新交握。帳戶與 session 本身沒有失效。
- 透過本機 `syncPause {paused:false}` 只重建同步連線，背景代理沒有重啟；使用者確認 Hub 恢復，稽核紀錄也確認後續 `send` 成功。
- 同步發布現在以 Hello 收到時間加十一小時為期限，到期取消發布（含等待中的網路呼叫），交回既有重連流程。維持原本十二小時校準上限與信封驗證，不停止對話程序。
- 回歸涵蓋已到重連時間、發布中到期、父層未被取消及發布狀態清理；把期限錯改為從現在起算後，兩個案例都會失敗。另跑同步端到端、遠端指令與時間邊界的 race 測試，以及 `go vet ./...`。
- 修正在獨立 worktree `myriagent-hub-clock-renew`；目前正式程序仍是 `c4ea4f1`，已重新校準，本次未重啟正在執行的工作。

Claude 因額度中斷後，從本機 session 與 worktree 接續，保留所有未提交內容。
第二波細目與來源在 [wave2-plan.md](wave2-plan.md)。

- 已整合：同步註冊接縫、CLI 熱更新、額度用完自動換帳戶、其他代理的對話匯入、電腦狀態與裝置清單、回收區與對話同步政策。
- 本次接續已整合：`w2-la`（邏輯帳戶／共享用量）、`w2-media`（上傳／媒體轉送／縮圖）、`w2-peer`（桌面發起遠端指令）、`w2-toksched`（token 與排程同步）與 `w2-layout`（主視窗版面同步）。媒體的快取交易邊界亦已修正。
- 尚未完成：裝置間檔案傳輸、遠端登入、協作人，以及第三波的多視窗、遠端桌面、自我更新等。
- 已確認決策：共享用量要做；媒體用短效存取 token；hub schema 升版前先備份；電腦互控與協作人登入在真實 hub 預設關閉。
- 推送與部署：本機 `go` 有重寫過的歷史；推送若需 `force-with-lease` 要先確認。新版 hub 部署也要先確認，部署前備份主機資料庫。

## 工作分配與狀態

| # | 範圍 | C# 來源 | 狀態 |
|---|---|---|---|
| 0 | 骨架：子指令、介面伺服器、WebSocket 橋接、Claude 基本對話、核准／問卷／計畫、佇列、停止、存檔 | Hub/、Agents/Claude* | ✅ |
| 1 | Claude 完整：附件與貼圖、子代理、背景工作、上下文用量、執行中插入（steer）、回溯、延伸、自動標題、輸出風格、自訂代理、/goal、token 計數 | Agents/Claude*、Hub/AgentHub.*.cs | 進行中 |
| 2 | Codex（app-server JSON-RPC） | Agents/Codex*、Cli/ | 進行中 |
| 3 | Antigravity、Grok（ACP） | Agents/Antigravity*、Agents/Grok* | 進行中 |
| 4 | 帳戶管理：隔離帳戶、登入登出（開終端機）、現有資料夾、用量查詢與儀表板、CLI 安裝更新、健康度 | Accounts/、Usage/、Cli/、Health/ | 進行中 |
| 5 | 排程與定時訊息（launchd／crontab）、執行列、git 狀態、背景程式、電腦狀態、檔案瀏覽與搜尋、語音通知 | Schedules/、Launch/、Git/、Background/、SystemStatus/、Files/、Speech/ | 進行中 |
| 6 | Hub 伺服器（`myriagent hub`）＋ agent 的同步：配對、對話同步、網頁版、遠端操作、協作人、發佈；Linux systemd／macOS launchd 安裝 | MyriagentHub/、Sync/、Myriagent.Protocol/ | A ✅（配對、對話同步、網頁版即時檢視、遠端送出／核准／停止、安裝）；B 已完成媒體、邏輯帳戶／共享用量、電腦狀態、排程與 token；協作人、檔案傳輸與發佈待做 |
| 7 | Mac 視窗程式（Swift＋WKWebView）、開機自動啟動、打包簽章公證、自我更新 | UI/、Update/、Myriagent.Mac/ | 進行中 |
| 8 | 遠端桌面、遠端執行（`myriagent remote`）、Desk（鎖定畫面支援） | RemoteDesk/、RemoteExec/、MyriagentDeskService/ | 等 6 |

## 第二波：邏輯帳戶與共享用量

W2-LA 已補上帳戶目錄、身分比對、在這台登入的宣告與共享用量。原有推得的 `la_` 識別碼保留為第一個連結的邏輯帳戶；同身分的其他電腦加入它。每個邏輯帳戶由一台電腦查官方用量，其餘重用；查詢者離線後重派，電腦與 hub 斷線五分鐘後恢復本機查詢。宣告和已確認的組織身分只存 `sync/account-links.json`，不存憑證。

同步擴充可用 `syncLogicalIDOf(s, localAccountID)`；hub 可用 `g.logicalOf(deviceID, localAccountID)` 與 `g.localAccountOn(logicalAccountID, deviceID)`。只在其他電腦登入的帳戶顯示為 `remoteOnly`，不再回送到 hub 的本機帳戶 State。

### 版面同步（Go 的單視窗版本）

`deviceLayout` 匯出主視窗的窗格與正式對話分頁，草稿與臨時對話不發布。
`layoutApply`／`layoutRestore` 先向網頁要未送出文字、保存上一份版面，再以 `init` 重建工作區。
Go 的 `init.layoutSyncRequest` 是這次重建的識別，網頁在套用 `init` 後送 `layoutReady {requestId}`；確認前不收舊頁面的 `layout`，最多保留 30 秒。
有文字或附件的草稿會列在 `restoredDrafts`，並立即補送完整 `conversation`。
目前只取來源的第一個視窗；其他電腦的對話副本尚未移植，這台無法對應的分頁會略過，窗格排列仍會套用。

## 本次接續的驗證結果

- `go vet ./...`、785 個網頁規則測試通過；Linux amd64 與 macOS arm64 的 `CGO_ENABLED=0` 建置通過。
- 完整 `go test -race -count=1 -timeout 20m -p 2 ./...` 執行完畢，只有 `TestMediaCredentialScan` 使用過期的硬編碼檔案大小而失敗：19 位元組文字誤報為 22，新增的截短檔案檢查因此正確拒絕。其餘案例及所有其他套件通過。
- 改用測試內容的實際大小、補上截短必須拒絕的斷言後，`go test -race -count=1 ./internal/agent -run TestMedia` 全數通過（68 秒）。這次重測前後沒有修改產品程式；沒有再重跑整個完整命令。
- 各包另有功能邊界與變異測試，並以暫存目錄、假 CLI 與本機 hub 驗證；尚未推送、部署或更新正在使用的 app。

## 電腦狀態：硬體詳細資訊

已實作獨立的背景硬體採集、`DeviceStats.hardware` 驗證與轉送、卡片概要/展開明細、CPU/記憶體/GPU/溫度走勢及有原因的警示。來源、各平台限制、測試及打包方式見 [hardware-monitor.md](hardware-monitor.md)。Windows C# 採集器與轉送亦已擴充並完成真機探針。新欄位需各台 agent 及 hub 更新才會出現；沒有硬體來源的數值明示未提供。

## 2026-12-13 Ivy Slack bot 的 Hub 管理

- 新增 Hub 的 Ivy 管理入口，經現有簽章同步連線讀取 iMac 的服務總覽、任務、核准、活動與差異；管理動作走 Ivy 原有工作流程。
- iMac 使用獨立 Ivy enabled/control 政策，不放寬其他遠端操作；保留全域暫停。固定本機橋接端點及0600憑證，不對外開8787。
- 操作編號跨重連保持穩定，Ivy 持久保存去重結果；送出後傳輸異常明確回報 unknown，不自動重做。
- 推送核對 head、開工核對版本、寫入核准核對命令摘要與期限；敏感內容先遮蔽再做差異預覽，截斷預覽不能核准推送。
- 規格與操作見 `docs/go/ivy-integration-plan.md`、`docs/go/ivy-integration.md`。Ivy 原始碼在獨立 skymirror-opsbot 專案，橋接驗證使用假 bot，沒有測試 Slack 寫入。
