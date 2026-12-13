# 在 Hub 管理 Ivy

Ivy 在 iMac 執行，Hub 提供總覽、任務、核准與活動管理頁。資料經 iMac 主動建立的同步連線傳送，8787 不需對外開放。只有 Hub 擁有者可以使用，其他電腦不能透過 peer 指令操作。

## 本機設定

在 iMac 的 `~/Library/Application Support/Myriagent/integrations/` 放置：

- `ivy.json`：`{"enabled":true,"control":true}`。enabled 允許查閱、control 允許管理，預設都是 false。全域同步／遠端暫停仍有效；不會開啟全機遠端控制。
- `ivy.token`：至少32字元的隨機橋接憑證，權限0600。只有 Ivy 與這台 Myriagent 共用，不傳到 Hub／網頁，不提交到git。

Ivy 只綁 `127.0.0.1:8787`。Myriagent 只連固定 `/bridge/v1`，不接受網頁指定 URL、連接埠、檔案或命令列。

## 使用與故障排查

登入 Hub，選 Ivy 與 iMac。只有畫面可見時才輪詢；資料過期或電腦離線時不能核准。推送核對 head_sha、開工核對版本、寫入核准核對完整命令摘要及期限，沿用 Ivy 原有執行規則。正常管理動作可能通知 Slack，與原本本機頁行為一致。

看不到資料時，檢查 iMac 在線、Ivy 服務、enabled、token與檔案權限。看得到但不能操作時，檢查 control、全域暫停與資料是否過期。關閉 enabled/control 不會停止 Ivy 本身。

管理操作不自動重送。斷線／逾時或結果不明時，先保留操作編號並查現況；不要換新編號再送同一動作。活動紀錄有筆數與傳輸大小上限，畫面會顯示限制提示；diff 過大時僅顯示明確標示的預覽並停用推送，必須回本機查看完整內容。

## 技術與稽核

`ivyRead`／`ivyAction` 使用既有簽章信封、裝置綁定、時間驗證、結果白名單。瀏覽器操作編號成為穩定 requestId；Ivy 先持久記錄摘要再做動作，同編號不同內容拒絕，中斷保持未知、不重新執行。橋接驗證 loopback、Host、Bearer；保留原本管理頁的 Host／Origin 防護。

來源稽核包含 `via=myriagent`、`actor=hub-owner`、requestId。回應經 Ivy 既有憑證遮蔽。此版不提供任意服務啟停、任意 shell、任意 HTTP 代理或 Slack 憑證編輯。
