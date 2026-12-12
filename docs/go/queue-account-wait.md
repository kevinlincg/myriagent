# 佇列等待換帳戶時無法恢復

## 原因

選擇背景工作結束後換帳戶時，`contextSwitchWaiting` 會阻止原帳戶先執行佇列。背景程序若是常駐服務（例如 gstack browse 的 bun server），可能持續存在，等待不會自行結束。

網頁原本只用「佇列非空且 header.running=false」判為普通暫停，錯誤提示按送出可繼續；後端卻會在等待換帳戶時忽略空白送出，因此呈現按鈕沒有反應。

## 修正

- 重用 `pendingSwitchView` 區分等待背景換帳戶與普通暫停。
- 顯示目標帳戶與等待原因，提供「取消換帳戶並繼續」；沿用既有取消換帳戶指令，保留帳戶、session、背景程序與排隊訊息。
- 背景等待時，空白送出不再提示可以恢復；新文字仍可排隊。
- 舊介面送空白指令被擋住時，後端回 toast 說明原因和帳戶選單的取消入口，不再無聲忽略。
- 不自動忽略或終止背景程序、不自行替使用者切帳戶。

## 驗證

- `TestQueueWaitEmptySendExplainsAccountBlock`：原始程式在行為斷言失敗；修正後通過。
- `go test -race -count=1 ./internal/agent -run 'TestQueueWaitEmptySendExplainsAccountBlock|TestContextHandoffBackgroundWaitKeepsQueueUntilTarget'`、`go vet ./...` 通過。
- 856 個網頁規則測試通過。
- 瀏覽器 `--sending` 新增的等待原因、取消指令不停止程序/刪訊息、解除後恢復送出三項均通過。原有 `sendingEnterWindowsTouch` 在本分支及 c4ea4f1 基準皆失敗；沒有宣稱整個探針全綠。
- 真實卡住對話透過既有 `setAccount` 指令選回目前帳戶解除等待；三則使用者原已排隊的測試依序收到回覆，queue=0、pendingAccount=null、原 session 不變，未停止常駐服務或重啟 app。
- macOS universal app 建置與臨時簽章驗證通過；介面修正須下次更新/重啟載入，真實對話本次已恢復。
