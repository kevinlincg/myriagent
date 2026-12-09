# 給 AI 代理的專案說明（Mac 版）

這份是在 Kevin 的 Mac 上開發時，代理（Claude Code、Codex、agy）累積下來的做法與踩過的坑。
原本放在本機的 Claude 記憶裡（`~/.claude-personal/projects/-Users-kevin-stranity/memory/myriagent-mac-port.md`），
搬進 repo 讓換電腦後一 clone 就有。`AGENTS.md` 指向這份。

## 這個 fork 是什麼

- 上游：`clodeku/myriagent`（Windows 的 .NET 10 app）。這個 fork（`kevinlincg/myriagent`）做 Mac 版，**自己用，不送 PR**。
- 分支：
  - `go` —— **目前的主線**。整套改寫成 Go（`cmd/`、`internal/`）＋ Swift 的薄視窗（`macos/`），介面網頁 `web/` 沿用。
    計畫、慣例與各項進度見 **`docs/go/PLAN.md`**（平行開發一定要先讀「程式碼的慣例」）。
  - `go-claude-chat`、`go-hub-sync` —— 還沒併進 `go` 的兩條工作（Claude 對話的完整功能、Hub 同步）。接手時先 rebase／merge 到 `go`。
  - `mac-port` —— 較早的做法：C# 原始碼連結＋`src/Myriagent.Mac/`。已整個包含在 `go` 的歷史裡，停止開發。
  - `main` —— 跟上游一樣，不要在上面開發。
- git remote：`fork` = kevinlincg/myriagent，`origin` = clodeku/myriagent（上游）。新電腦 clone 的話 origin 就是 fork，要看上游請自己加。

## Go 版怎麼建置與測試

```bash
go vet ./... && go test -race -count=1 ./...   # CI（.github/workflows/go.yml）在 Linux 與 macOS 都跑
macos/build.sh                                  # 產生 dist/Clode Myriagent.app 與 zip（臨時簽章）
```

- 不用 cgo（要能 `CGO_ENABLED=0` 交叉編譯）。需要 Objective-C 的東西放 Swift（`macos/main.swift`）。
- CLI 用「假 CLI」測：測試執行檔在 `MYRIAGENT_FAKE_CLI=<名稱>` 時扮演那個 CLI（`internal/agent/fakecli_test.go`）。
- 關鍵修正要做變異測試（故意改壞看測試會不會紅）。

## 實測時的坑（每個都花過一輪才發現）

- 測試 app 是完整的 app，會做正式版會做的事：新資料夾的預設值會**自動更新你的 CLI**、語音通知會出聲、
  新對話預設用「最近的資料夾」而且會對它**自動 git pull**。測試用的資料夾先在 settings.json 關掉
  `AutoUpdateCli`、`AutoUpdateApp`、`VoiceNotifications`，也別把對話的資料夾設成開發中的 repo。
- Go 版用獨立資料夾試跑，不碰平常的帳戶：`go run ./cmd/myriagent agent --data <暫存資料夾> --open`（用瀏覽器開介面）。
  直接開 `Clode Myriagent.app` 會安裝登入自動啟動的 LaunchAgent、用正式資料夾 `~/Library/Application Support/Myriagent`。
- C# 的 mac-port 版可用 `--env MYRIAGENT_MAC_DEBUG=<資料夾>` 遠端驅動：往那個資料夾丟 `x.js` 會在主視窗執行、結果寫 `x.out`，`x.shot` 存畫面。
- 從終端機 `open` 啟動會繼承當下的 `CLAUDE_CONFIG_DIR`；從 Finder 開則是 `~/.claude`。
- macOS 的原生 Claude：`~/.local/bin/claude` 是捷徑，指到 `~/.local/share/claude/versions/<版本>`；
  執行中的 Claude 鎖著自己那一版（`locks/<版本>.lock`），那不是安裝。
- macOS 不給讀系統內建程式（/bin/sleep、/bin/bash）的環境變數，自己裝的（node、claude）讀得到。
- 螢幕鎖著時 WKWebView 的 `document.hidden` 是 true：電腦狀態、燈號、動畫不會動，不是 bug。
- agy 多帳號：agy 的登入存在鑰匙圈固定名稱 `gemini`／`antigravity`，**預設鑰匙圈跟著 HOME 走**，
  所以每個 agy 帳戶給一個假 HOME（`accounts/<id>/agy-home`：自己的鑰匙圈＋.gemini/antigravity-cli，其餘連結回真家）。
  agy 開的 zsh／bash 靠 ZDOTDIR／BASH_ENV 小腳本把 HOME 換回真家。**刪帳戶前先拆連結，絕不順著連結刪到真家。**
- 新增帳戶可以「使用現有的設定資料夾」（Windows 版沒有）：Kevin 的終端機有 `~/.claude`、`~/.claude-personal`、`~/.claude-alt` 三份，
  這樣 skill、外掛才能共用。

## C# 版（mac-port 分支、上游）相關

- 本機沒裝 .NET 10 時，用 fork 的 GitHub Actions 當編譯器（macOS runner 偶爾排不到，`gh run rerun <run> --failed`；
  arm64 常排不到時改 `macos-26-intel`）。
- .NET 在非 Windows 呼叫 `Thread.SetApartmentState` 會丟例外；`[DllImport("kernel32…")]` 編得過、執行才炸，
  用 `grep -rnE 'DllImport|LibraryImport' | grep -v '\.Win\.cs'` 清查。

## 寫作風格

註解、commit 訊息、給使用者看的文字一律繁體中文，白話。
