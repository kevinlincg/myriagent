package syncproto

import (
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/sysstat"
	"testing"
)

func TestHardwareSurvivesWireAndWeb(t *testing.T) {
	rpm := sysstat.Fan{Name: "風扇 1", RPM: 2000}
	ds := FromSysstat(sysstat.Stats{MemTotal: 100, Hardware: &sysstat.Hardware{Fans: []sysstat.Fan{rpm}, ActiveAgents: []string{"Codex · 1 個工作"}}})
	if p := CheckStats(&ds); p != "" {
		t.Fatal(p)
	}
	wire, err := json.Marshal(ds)
	if err != nil {
		t.Fatal(err)
	}
	var copy DeviceStats
	if err = json.Unmarshal(wire, &copy); err != nil {
		t.Fatal(err)
	}
	if copy.Hardware == nil || len(copy.Hardware.Fans) != 1 || copy.Hardware.Fans[0] != rpm {
		t.Fatal("同步遺失風扇")
	}
	v := WebView(nil, true, nil, 1, 0, copy)
	if v["hardware"].(*sysstat.Hardware).ActiveAgents[0] != "Codex · 1 個工作" {
		t.Fatal("網頁遺失工作摘要")
	}
	copy.Hardware.Fans[0].RPM = -5
	if CheckStats(&copy) == "" {
		t.Fatal("同步接受負轉速")
	}
}
