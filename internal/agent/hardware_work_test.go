package agent

import (
	"github.com/kevinlincg/myriagent/internal/sysstat"
	"testing"
)

func TestHardwareWorkIsPrivateAndImmutable(t *testing.T) {
	h := &Hub{convs: map[string]*Conv{
		"1": {Meta: ConvMeta{Provider: "Codex"}, running: true},
		"2": {Meta: ConvMeta{Provider: "Codex"}, running: true},
		"3": {Meta: ConvMeta{Provider: "Claude"}, running: false},
	}}
	base := &sysstat.Hardware{ActiveAgents: []string{"原快取"}}
	s := h.hardwareWorkLocked(base)
	if len(s.ActiveAgents) != 1 || s.ActiveAgents[0] != "Codex · 2 個工作" {
		t.Fatalf("工作計數錯誤：%+v", s)
	}
	if base.ActiveAgents[0] != "原快取" {
		t.Fatal("更新工作不可改掉共享快取")
	}
	h.convs = map[string]*Conv{}
	if got := h.hardwareWorkLocked(base); got.ActiveAgents == nil || len(got.ActiveAgents) != 0 {
		t.Fatal("可辨識已回報的空清單")
	}
}
