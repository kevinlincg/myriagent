package hubserver

func init() {
	registerBrowserInit("hostCapabilities", func(g *gateway, bc *browserConn) any {
		return map[string]bool{"conversationRead": false, "deviceBrowse": false, "quickChatHistory": false}
	})
}
