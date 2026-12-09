package agent

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

// 熱更新協調還沒移植：三個指令認得、不改任何狀態、不再落到「還沒支援的指令」
func TestCliHotUpdateCommandsAreRecognizedNoops(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(log.Writer())
	h.mu.Lock()
	beforeCli := len(h.cliViews())
	h.mu.Unlock()
	for _, m := range []map[string]any{
		{"cmd": "cliApplyNow", "provider": "Claude"},
		{"cmd": "cliApplyNow", "conversationId": id},
		{"cmd": "cliContinue", "conversationId": id},
		{"cmd": "cliCancelUpdate", "provider": "Claude"},
		{"cmd": "cliApplyNow", "provider": "Nope"},
		{"cmd": "cliContinue"},
		{"cmd": "cliCancelUpdate"},
	} {
		tv.send(m)
	}
	if strings.Contains(buf.String(), "還沒支援的指令") {
		t.Fatalf("不該落到未支援：%s", buf.String())
	}
	h.mu.Lock()
	c := h.convs[id]
	idle := !c.running && c.Meta.IsDraft
	after := len(h.cliViews())
	h.mu.Unlock()
	if !idle || after != beforeCli {
		t.Fatal("什麼都不該改")
	}
}
