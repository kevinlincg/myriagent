package hubserver

import (
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"regexp"
)

var parallelLocalID = regexp.MustCompile(`^c[0-9a-f]{16}$`)

func init() {
	registerBrowserInit("parallelTasks", func(g *gateway, bc *browserConn) any { return true })
	registerOutputRewriter("parallelTask", func(g *gateway, deviceID string, msg map[string]any) (map[string]any, bool) {
		if msg["type"] != "parallelTaskCreated" {
			return msg, true
		}
		child, ok := msg["childConversationId"].(string)
		if !ok || !parallelLocalID.MatchString(child) {
			return nil, false
		}
		msg["childConversationId"] = syncproto.ServerConversationID(deviceID, child)
		return msg, true
	})
}
