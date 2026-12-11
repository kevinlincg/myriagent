package sysstat

import (
	"math"
	"strings"
	"testing"
	"time"
)

func TestHardwareMacmonUnitsAndMissing(t *testing.T) {
	var h Hardware
	if err := ParseMacmon([]byte(`{"gpu_usage":[888,0.35],"temp":{"cpu_temp_avg":62.2,"gpu_temp_avg":55.1},"sys_power":24.5,"memory":{"swap_usage":1024},"soc":{"chip_name":"Apple M5 Max"}}`), &h); err != nil {
		t.Fatal(err)
	}
	if h.GPUUtil == nil || *h.GPUUtil != 35 || *h.PowerWatts != 24.5 || *h.SwapUsed != 1024 || h.GPUMemTotal != nil {
		t.Fatalf("單位或缺值不正確：%+v", h)
	}
	if err := ParseMacmon([]byte(`{"gpu_usage":[1,2]}`), &h); err == nil || *h.GPUUtil != 35 {
		t.Fatal("無效回應不應蓋掉已驗證資料")
	}
	var absent Hardware
	if err := ParseMacmon([]byte(`{}`), &absent); err != nil || absent.GPUUtil != nil || absent.PowerWatts != nil {
		t.Fatal("缺值不可當成零")
	}
}
func TestHardwareBounds(t *testing.T) {
	for _, h := range []*Hardware{{CPUTemp: ptr(math.NaN())}, {GPUUtil: ptr(101.0)}, {PowerWatts: ptr(math.Inf(1))}, {SwapUsed: ptr(int64(-1))}, {Fans: []Fan{{"fan", -1}}}, {Processes: []Process{{"secret\ncmd", 1, 10}}}, {GPUMemUsed: ptr(int64(5))}, {GPUMemUsed: ptr(int64(20)), GPUMemTotal: ptr(int64(10))}, {ActiveAgents: []string{"bad\nprovider"}}, {MemoryStall: ptr(100.1)}} {
		if ValidateHardware(h) {
			t.Fatalf("接受了無效資料：%+v", h)
		}
	}
	if !ValidateHardware(&Hardware{Fans: []Fan{{"風扇 1", 0}}, GPUUtil: ptr(0.0), BatteryPct: ptr(0.0)}) {
		t.Fatal("實測零應有效")
	}
}
func TestHardwareProcessPrivacy(t *testing.T) {
	p := parseProcesses("  25.5 2048 /Applications/Test App.app/Contents/MacOS/test-app\nNaN 10 evil\n1.0 -1 evil\n0 1024 /usr/bin/clang\n")
	if len(p) != 2 || p[0].Name != "test-app" || p[0].MemBytes != 2097152 || strings.Contains(p[0].Name, "/") {
		t.Fatalf("程序應只含名稱與數值：%+v", p)
	}
}
func TestHardwareCommandBounded(t *testing.T) {
	var out limitedOutput
	if _, err := out.Write(make([]byte, 512*1024+1)); err == nil {
		t.Fatal("輸出應有上限")
	}
	start := time.Now()
	if _, err := hardwareCommand("/bin/sleep", "10"); err == nil || time.Since(start) > 5*time.Second {
		t.Fatal("外部工具應逾時停止")
	}
}
