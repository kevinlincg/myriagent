package agent

import "log"

// CLI 熱更新的三個指令（cliApplyNow、cliContinue、cliCancelUpdate；C# 的 AgentHub.Restart.cs、CliRestartRules.cs）。
//
// 這三個指令都是對「熱更新協調」的狀態做事：更新屏障排空中（CliView.update.phase = draining）、對話排定了換版
// （Header.restart.canApplyNow）、換版後沒有自動接續（Header.restart.canContinue）。Go 版還沒有那一整套
// （更新屏障、各 CLI 會話的 RestartAsync／安全點事件、接續訊息、continue.json）：startCLIUpdate 遇到執行中的對話
// 一律拒絕更新（climgr.go），標頭的 restart 恆為 null、CLI 卡沒有 update 欄位——網頁因此不會出現這三個按鈕。
//
// 規格對「沒有可處理的」一律是忽略（web-protocol：沒有可套用的就忽略、對話不在可繼續的狀態就忽略、換檔已開始就忽略），
// 所以這裡的處理＝認得指令、記一筆、什麼都不改；不假裝有重開或接續。等熱更新協調移植後，把這裡換成真的處理即可。

func init() {
	registerCommand("cliApplyNow", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if p := str(msg, "provider"); providerNames[p] != "" || c != nil {
			log.Printf("cliApplyNow：這一版沒有 CLI 熱更新的協調，沒有可以套用的（provider=%q）", p)
		}
	})
	registerCommand("cliContinue", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if c != nil {
			log.Printf("cliContinue：這一版沒有 CLI 熱更新的協調，對話 %s 不在可繼續的狀態", c.Meta.ID)
		}
	})
	registerCommand("cliCancelUpdate", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		if p := str(msg, "provider"); providerNames[p] != "" {
			log.Printf("cliCancelUpdate：這一版沒有更新屏障，%s 沒有排空中的更新可取消", p)
		}
	})
}
