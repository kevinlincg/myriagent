package hubserver

import (
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"testing"
)

func TestParallelTaskOutputMapsOnlyOwningDeviceChild(t *testing.T) {
	rewrite := outputRewriters["parallelTask"]
	msg := map[string]any{"type": "parallelTaskCreated", "conversationId": "c1111111111111111", "childConversationId": "c2222222222222222"}
	got, ok := rewrite(nil, "d_test", msg)
	if !ok || got["childConversationId"] != syncproto.ServerConversationID("d_test", "c2222222222222222") {
		t.Fatal("子對話必須由來源裝置重寫", got)
	}
	for _, invalid := range []any{nil, "../../outside", syncproto.ServerConversationID("d_other", "c2222222222222222")} {
		if _, ok := rewrite(nil, "d_test", map[string]any{"type": "parallelTaskCreated", "childConversationId": invalid}); ok {
			t.Fatalf("拒絕任意子ID：%v", invalid)
		}
	}
}
