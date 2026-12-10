# Mac 圖片附件與現有 session 的修正

## 原因與修正

- 檔案拖放原本缺少 `postMessageWithAdditionalObjects`。現在 Go 的本機橋接能把 File 內容以同源 FormData 上傳，並且讓迴紋針使用 HTML 選檔。同一對話上傳時，提早按送出會保留輸入文字，附件不會落到下一則訊息。
- 原生 Cmd+V 原本只走 WebKit 的一般貼上。現在 PNG／TIFF 截圖會送到目前聚焦的對話輸入框，TIFF 先轉成 PNG；文字與 Finder 檔案保持原生行為。焦點切換、關閉對話及圖片讀取期間的快速送出都有回歸測試。
- 本機正在使用的 `4ce8673` 只有歷史對話匯入前端，還沒有後端。後端已在 `b42634e`／`fdaa5f8` 加入；這次補上 Claude／Codex 匯入後真正續接原 session 的回歸，不另建或 fork session，也不破壞來源逐字稿。

## 驗證

- `go vet ./...`、本機上傳與匯入續聊的相關 race 測試通過。
- 797 個網頁規則測試通過；Swift 的 arm64／x86_64 編譯及完整通用 Mac app 建置／簽章驗證通過。
- 具名合成剪貼簿的原生 PNG／TIFF → WKWebView → 真正 Composer → Go 附件端到端測試通過；同頁再以真正 File／FormData 上傳 PNG 與文字文件，共有 4 個附件、3 張已載入的縮圖。
- 測試使用暫存資料夾、假 CLI、非持久 WebKit cookie；沒有取用使用者一般剪貼簿，也沒有安裝或重啟正式 agent。
- 各包的變異測試與獨立只讀審查通過。本次未重跑約十二分鐘的完整 Go race 套件。

## 套用到正在使用的 app

原始碼合併不等於正在執行的 app 已更新。更新需同時切換 Go agent 與 Swift 視窗，之後核對 `init.app.build` 與 app 的 `CFBundleVersion`。
`ensureAgent()` 目前只比對執行檔路徑，單純重新開啟同一路徑的視窗不保證常駐 agent 已換版。
建置應使用獨立 worktree，避免在其他對話執行中覆蓋或重啟正式 app；先準備好安裝包，再選擇更新時機。
