# Ivy 服務整合

## 目標與範圍

讓擁有者在 Myriagent Hub 內直接管理 iMac 的 Ivy Slack bot。使用原有同步連線；不新增公網埠、不傳 Slack 金鑰、不改全機遠端控制設定。

本次包含服務總覽、任務／差異、活動、待核准事項、建卡、開始／拒絕、繼續／推送、寫入核准與 fixer 操作。機器重啟與任意服務／任意 URL／任意 shell 不在範圍。

## 分工與串接

- Myriagent `ivyRead`／`ivyAction` 使用既有簽章指令與去重流程。
- iMac `integrations/ivy.json` 提供專用 enabled/control 政策，預設關閉；保留全域暫停語意。
- iMac Myriagent 只連固定 `127.0.0.1:8787/bridge/v1`，憑證在 `integrations/ivy.token`（0600）。
- Ivy bridge 驗證 loopback／Host／Bearer、限制 body 大小與資源、拒絕任意路徑；對動作持久記錄 requestId + digest，未知狀態不自動重做。
- 讀取沿用 Ivy 既有遮蔽邏輯；寫入核准需核對看到的命令／期限，推送需核對 head_sha。
- Hub 介面在頁面可見時才輪詢，每次最多一個讀取；動作不自動重送。所有外來內容以文字呈現。

## 驗證合約

1. Go：專用協定形狀、未啟用／唯讀／全域暫停、簽章與擁有者、固定端點、回應大小、斷線／錯誤；`CGO_ENABLED=0 go test -race ./internal/agent ./internal/syncproto ./internal/hubserver -run Ivy` 及 `go vet ./...`。
2. Ivy：假 bot／假 Slack 測試身分驗證、loopback、body、資源、遮蔽、stale 命令／版本、同 requestId 重播／衝突、unknown 動作；不以正式 Slack 呼叫測試。
3. 前端：規則測試與瀏覽器檢查，包含頁面入口、選機、空資料、離線、輪詢、過期核准、等待中按鈕與結果不明。
4. 跨端隔離測試：連通後只能取得指定服務資料；未登入 Hub、錯誤／缺少 token、未啟用 control 不能執行。
5. 部署：先備份 Ivy 的被改檔案與 Myriagent 舊程式／資料；不覆寫 Ivy 既有未提交修改。正式只測讀取與狀態回連，不產生 Slack 訊息、不核准、不推送。

## 已知部署條件

研究時 Ivy 目錄有其他代理未提交工作；只能將已審查的增量安全套入，若同檔已變則重新比對，不可整檔覆蓋。現有 iMac Myriagent 遠端操作為 Off，本次使用獨立 Ivy 權限。
