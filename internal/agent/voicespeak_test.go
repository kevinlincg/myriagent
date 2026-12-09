package agent

import (
	"strings"
	"testing"
)

// 朗讀：用假的聲音引擎，不出聲
func setupFakeSpeech(t *testing.T) *fakeSpeech {
	t.Helper()
	f := newFakeSpeech()
	oldE, oldC := newSpeechEngine, speechToolCheck
	newSpeechEngine = func() (speechEngine, error) { return f, nil }
	speechToolCheck = func() string { return "" }
	t.Cleanup(func() { newSpeechEngine, speechToolCheck = oldE, oldC })
	return f
}

func TestSpeakItemAndStop(t *testing.T) {
	f := setupFakeSpeech(t)
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	c := h.convs[id]
	reply := c.addItem("Assistant")
	reply.Text = "好的，**我來看**。\n```sh\nls -la\n```\n看 https://example.test/x 就知道"
	empty := c.addItem("Assistant")
	empty.Text = "  \n"
	replyID, emptyID := reply.ID, empty.ID
	h.mu.Unlock()

	tv.send(map[string]any{"cmd": "speakItem", "conversationId": id, "itemId": replyID})
	waitForSpeech(t, "念出回覆", func() bool {
		s := f.startedList()
		return len(s) == 1 && s[0] == "好的，我來看。 "+speechCodeBlockSay+" 看 連結 就知道"
	})
	f.mu.Lock()
	tn := f.tunings[0]
	f.mu.Unlock()
	if tn != (voiceTuning{voiceDefaultSpeed, voiceDefaultPitch}) {
		t.Fatalf("用設定的語速音調：%v", tn)
	}
	// 再按一次：先停下正在念的，再重念
	tv.send(map[string]any{"cmd": "speakItem", "conversationId": id, "itemId": replyID})
	waitForSpeech(t, "重念", func() bool { return len(f.startedList()) == 2 })
	f.mu.Lock()
	stopped := len(f.stopped)
	f.mu.Unlock()
	if stopped != 1 {
		t.Fatalf("第二次要先停下第一次：%d", stopped)
	}
	tv.send(map[string]any{"cmd": "speakStop"})
	waitForSpeech(t, "停止", func() bool { f.mu.Lock(); defer f.mu.Unlock(); return len(f.stopped) == 2 })
	// 沒有可念的文字、找不到的項目
	tv.send(map[string]any{"cmd": "speakItem", "conversationId": id, "itemId": emptyID})
	toastWith(tv, "這則沒有可以朗讀的文字")
	tv.send(map[string]any{"cmd": "speakItem", "conversationId": id, "itemId": "nope"})
	if n := len(f.startedList()); n != 2 {
		t.Fatalf("不該再念：%d", n)
	}
	// 不看 voiceNotifications：預設是關的也念（上面已驗證）
}

func TestSpeakItemNoEngineExplains(t *testing.T) {
	f := setupFakeSpeech(t)
	speechToolCheck = func() string { return "這台沒有 spd-say（speech-dispatcher），沒辦法朗讀" }
	h, tv := newTestHub(t)
	id := tv.newDraft()
	h.mu.Lock()
	it := h.convs[id].addItem("Assistant")
	it.Text = "你好"
	itID := it.ID
	h.mu.Unlock()
	tv.send(map[string]any{"cmd": "speakItem", "conversationId": id, "itemId": itID})
	m := toastWith(tv, "沒辦法朗讀")
	if m["level"] != "error" || !strings.Contains(m["text"].(string), "spd-say") {
		t.Fatalf("要說明缺什麼：%v", m)
	}
	if len(f.startedList()) != 0 {
		t.Fatal("沒有引擎不該念")
	}
}
