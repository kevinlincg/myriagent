package sysstat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Hardware 為選填感測值；nil 表示未提供，0 是實際量到的零。程序只送名稱，不送命令列。
type Hardware struct {
	ActiveAgents []string `json:"activeAgents"`
	MemoryStall  *float64 `json:"memoryStall,omitempty"`

	AgeMs          int64     `json:"ageMs"`
	CPUTemp        *float64  `json:"cpuTemp,omitempty"`
	GPUTemp        *float64  `json:"gpuTemp,omitempty"`
	GPUUtil        *float64  `json:"gpuUtil,omitempty"`
	GPUName        string    `json:"gpuName,omitempty"`
	GPUMemUsed     *int64    `json:"gpuMemUsed,omitempty"`
	GPUMemTotal    *int64    `json:"gpuMemTotal,omitempty"`
	Fans           []Fan     `json:"fans,omitempty"`
	Fanless        *bool     `json:"fanless,omitempty"`
	SwapUsed       *int64    `json:"swapUsed,omitempty"`
	MemoryPressure string    `json:"memoryPressure,omitempty"`
	BatteryPct     *float64  `json:"batteryPct,omitempty"`
	AC             *bool     `json:"ac,omitempty"`
	Charging       *bool     `json:"charging,omitempty"`
	PowerWatts     *float64  `json:"powerWatts,omitempty"`
	Thermal        string    `json:"thermal,omitempty"`
	DiskRead       *int64    `json:"diskRead,omitempty"`
	DiskWrite      *int64    `json:"diskWrite,omitempty"`
	Processes      []Process `json:"processes,omitempty"`
	SensorNote     string    `json:"sensorNote,omitempty"`
}
type Fan struct {
	Name string  `json:"name"`
	RPM  float64 `json:"rpm"`
}
type Process struct {
	Name     string  `json:"name"`
	CPU      float64 `json:"cpu"`
	MemBytes int64   `json:"memBytes"`
}

func ptr[T any](v T) *T { return &v }

// ValidateHardware 對跨機器傳輸的選填資料做界線檢查（不讓 NaN、任意長清單或無效容量進看板）。
func ValidateHardware(h *Hardware) bool {
	if h == nil {
		return true
	}
	valid := func(p *float64, lo, hi float64) bool {
		return p == nil || (!math.IsNaN(*p) && !math.IsInf(*p, 0) && *p >= lo && *p <= hi)
	}
	size := func(p *int64, hi int64) bool { return p == nil || (*p >= 0 && *p <= hi) }
	clean := func(s string, n int) bool { return s == "" || Clean(s, n) == s }
	if h.AgeMs < 0 || h.AgeMs > 3600000 || !valid(h.MemoryStall, 0, 100) || !valid(h.CPUTemp, -50, 150) || !valid(h.GPUTemp, -50, 150) || !valid(h.GPUUtil, 0, 100) || !valid(h.BatteryPct, 0, 100) || !valid(h.PowerWatts, 0, 10000) || !size(h.SwapUsed, MaxBytes) || !size(h.GPUMemUsed, MaxBytes) || !size(h.GPUMemTotal, MaxBytes) || !size(h.DiskRead, MaxRate) || !size(h.DiskWrite, MaxRate) {
		return false
	}
	if (h.GPUMemUsed == nil) != (h.GPUMemTotal == nil) || (h.GPUMemTotal != nil && (*h.GPUMemTotal <= 0 || *h.GPUMemUsed > *h.GPUMemTotal)) {
		return false
	}
	if !clean(h.GPUName, 80) || !clean(h.SensorNote, 120) || len(h.Fans) > 8 || len(h.Processes) > 5 {
		return false
	}
	if h.MemoryPressure != "" && h.MemoryPressure != "normal" && h.MemoryPressure != "warning" && h.MemoryPressure != "critical" {
		return false
	}
	if h.Thermal != "" && h.Thermal != "nominal" && h.Thermal != "fair" && h.Thermal != "serious" && h.Thermal != "critical" {
		return false
	}
	if len(h.ActiveAgents) > 5 {
		return false
	}
	for _, a := range h.ActiveAgents {
		if a == "" || !clean(a, 80) {
			return false
		}
	}
	for _, f := range h.Fans {
		if f.Name == "" || !clean(f.Name, 40) || !valid(&f.RPM, 0, 50000) {
			return false
		}
	}
	for _, p := range h.Processes {
		if p.Name == "" || !clean(p.Name, 80) || !valid(&p.CPU, 0, 409600) || p.MemBytes < 0 || p.MemBytes > MaxBytes {
			return false
		}
	}
	return true
}

var sharedHardware hardwareCache

type hardwareCache struct {
	mu     sync.Mutex
	latest *Hardware
	at     time.Time
	busy   bool
}

// 感測器採集最多每五秒一次，在背景跑；慢工具不擋一秒一次的 CPU／網路取樣。
func (c *hardwareCache) sample() *Hardware {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.busy && time.Since(c.at) >= 5*time.Second {
		c.busy = true
		go func() {
			h := readHardware()
			if !ValidateHardware(h) {
				h = &Hardware{SensorNote: "感測器回傳無效資料"}
			}
			c.mu.Lock()
			c.latest = h
			c.at = time.Now()
			c.busy = false
			c.mu.Unlock()
		}()
	}
	if c.latest == nil {
		return nil
	}
	h := *c.latest
	h.AgeMs = max(0, time.Since(c.at).Milliseconds())
	return &h
}

type limitedOutput struct{ bytes.Buffer }

func (b *limitedOutput) Write(p []byte) (int, error) {
	if b.Len()+len(p) > 512*1024 {
		return 0, errors.New("感測資料超過上限")
	}
	return b.Buffer.Write(p)
}
func hardwareCommand(name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 200 * time.Millisecond
	var b limitedOutput
	cmd.Stdout = &b
	cmd.Stderr = io.Discard
	err := cmd.Run()
	return b.Bytes(), err
}

// ParseMacmon 只採用 macmon 已定義的實測欄位；統一記憶體不假裝成專用 VRAM。
func ParseMacmon(b []byte, h *Hardware) error {
	var v struct {
		GPU  []float64 `json:"gpu_usage"`
		Temp struct {
			CPU *float64 `json:"cpu_temp_avg"`
			GPU *float64 `json:"gpu_temp_avg"`
		} `json:"temp"`
		Power  *float64 `json:"sys_power"`
		Memory struct {
			Swap *int64 `json:"swap_usage"`
		} `json:"memory"`
		SOC struct {
			Name string `json:"chip_name"`
		} `json:"soc"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(b), &v); err != nil {
		return err
	}
	next := *h
	if len(v.GPU) == 2 {
		next.GPUUtil = ptr(v.GPU[1] * 100)
	}
	if v.SOC.Name != "" {
		next.GPUName = Clean(v.SOC.Name+" GPU", 80)
	}
	if v.Temp.CPU != nil {
		next.CPUTemp = v.Temp.CPU
	}
	if v.Temp.GPU != nil {
		next.GPUTemp = v.Temp.GPU
	}
	if v.Power != nil {
		next.PowerWatts = v.Power
	}
	if v.Memory.Swap != nil {
		next.SwapUsed = v.Memory.Swap
	}
	if !ValidateHardware(&next) {
		return errors.New("感測值超出範圍")
	}
	*h = next
	return nil
}

func readProcesses() []Process {
	args := []string{"-A", "-o", "pcpu=,rss=,comm=", "-r"}
	if runtime.GOOS == "linux" {
		args = []string{"-A", "-o", "pcpu=,rss=,comm=", "--sort=-pcpu"}
	}
	b, err := hardwareCommand("ps", args...)
	if err != nil {
		return nil
	}
	return parseProcesses(string(b))
}
func parseProcesses(s string) []Process {
	var out []Process
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) < 3 {
			continue
		}
		cpu, e1 := strconv.ParseFloat(f[0], 64)
		mem, e2 := strconv.ParseInt(f[1], 10, 64)
		name := Clean(filepath.Base(strings.Join(f[2:], " ")), 80)
		if e1 != nil || e2 != nil || name == "" || cpu < 0 || cpu > 409600 || math.IsNaN(cpu) || math.IsInf(cpu, 0) || mem < 0 || mem > MaxBytes/1024 {
			continue
		}
		out = append(out, Process{Name: name, CPU: cpu, MemBytes: mem * 1024})
		if len(out) == 5 {
			break
		}
	}
	return out
}
