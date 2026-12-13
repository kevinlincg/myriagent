//go:build windows

package sysstat

import (
	"encoding/json"
	"testing"
)

func TestWindowsHardwareNative(t *testing.T) {
	h := readHardware()
	if !ValidateHardware(h) {
		t.Fatal("invalid hardware")
	}
	if h.MemoryPressure == "" {
		t.Fatal("missing native memory pressure")
	}
	b, _ := json.Marshal(h)
	t.Log(string(b))
}
