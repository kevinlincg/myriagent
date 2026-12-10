package syncproto

import "testing"

func TestQueueCommandShapesAndTier(t *testing.T) {
	id := ServerConversationID("d_0000000000000000000000TEST", "c1111111111111111")
	for _, mode := range []any{nil, "queue", "steer"} {
		cmd := map[string]any{"cmd": "send", "conversationId": id, "text": "訊息", "sendMode": mode}
		if err := CheckShape(cmd); err != nil {
			t.Fatalf("sendMode=%v：%v", mode, err)
		}
	}
	if CheckShape(map[string]any{"cmd": "send", "conversationId": id, "text": "訊息", "sendMode": "auto"}) == nil {
		t.Fatal("未知送出方式不能接受")
	}
	edit := map[string]any{"cmd": "editQueued", "conversationId": id, "id": "queue-one", "text": "修改後", "requestId": "request"}
	if err := CheckShape(edit); err != nil {
		t.Fatal(err)
	}
	if !OutputAllowed("send", "sendAccepted") {
		t.Fatal("先前脈絡已接受的回覆必須可轉送")
	}
	if !OutputAllowed("editQueued", "editQueuedResult") {
		t.Fatal("遠端編輯ACK必須可回傳")
	}
	for _, server := range []bool{false, true} {
		for _, mode := range []string{"Ask", "FullAccess"} {
			facts := TierFacts{Mode: &mode}
			got := EvaluateTier(edit, facts, server)
			want := EvaluateTier(map[string]any{"cmd": "send"}, facts, server)
			if got != want {
				t.Fatalf("編輯層級必須等同send：%v != %v", got, want)
			}
		}
	}
}
