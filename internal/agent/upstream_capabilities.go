package agent

// 共用上游介面時，尚未移植的遠端功能保留舊入口，避免出現無法完成的操作。
func init() {
	registerInitField("hostCapabilities", func(h *Hub, v *View) any {
		return map[string]bool{"conversationRead": false, "deviceBrowse": false, "quickChatHistory": true}
	})
}
