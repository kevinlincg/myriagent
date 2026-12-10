package syncproto

import "testing"

func TestParallelTaskCommandShapeTierAndOutputs(t *testing.T) {
	id := ServerConversationID("d_0000000000000000000000TEST", "c1111111111111111")
	cmd := map[string]any{"cmd": "parallelTask", "conversationId": id, "text": "只做獨立支線"}
	if err := CheckShape(cmd); err != nil {
		t.Fatal(err)
	}
	for _, server := range []bool{true, false} {
		for _, mode := range []string{"Ask", "FullAccess"} {
			f := TierFacts{Mode: &mode}
			if EvaluateTier(cmd, f, server) != EvaluateTier(map[string]any{"cmd": "send"}, f, server) {
				t.Fatal("不能降級輸入政策")
			}
		}
	}
	for _, typ := range []string{"parallelTaskCreated", "sendRejected"} {
		if !OutputAllowed("parallelTask", typ) {
			t.Fatalf("缺少回覆型別%s", typ)
		}
	}
	if OutputAllowed("send", "parallelTaskCreated") {
		t.Fatal("支線ACK不可由一般send偽造")
	}
	cmd["accountId"] = "任意其他帳戶"
	if CheckShape(cmd) == nil {
		t.Fatal("支線不能越過來源指定帳戶")
	}
}
