//go:build linux

package sysstat

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

func readNumber(p string) *float64 {
	b, e := os.ReadFile(p)
	if e != nil {
		return nil
	}
	v, e := strconv.ParseFloat(strings.TrimSpace(string(b)), 64)
	if e != nil {
		return nil
	}
	return &v
}
func readText(p string) string { b, _ := os.ReadFile(p); return strings.TrimSpace(string(b)) }

var hardwareDisk struct {
	sync.Mutex
	read, write int64
	at          time.Time
}

func readHardware() *Hardware {
	h := &Hardware{Processes: readProcesses()}
	for _, p := range glob("/sys/class/hwmon/hwmon*") {
		chip := Clean(readText(filepath.Join(p, "name")), 24)
		for _, f := range glob(filepath.Join(p, "fan*_input")) {
			if v := readNumber(f); v != nil && *v >= 0 && *v <= 50000 && len(h.Fans) < 8 {
				h.Fans = append(h.Fans, Fan{Name: Clean(chip+" "+strings.TrimSuffix(filepath.Base(f), "_input"), 40), RPM: *v})
			}
		}
		for _, f := range glob(filepath.Join(p, "temp*_input")) {
			label := strings.ToLower(readText(strings.TrimSuffix(f, "_input") + "_label"))
			// 只用標明 CPU／封裝的感測器，不把主機板或磁碟溫度當 CPU。
			cpu := chip == "coretemp" || chip == "k10temp" || strings.Contains(label, "cpu") || strings.Contains(label, "package")
			if v := readNumber(f); cpu && v != nil {
				t := *v / 1000
				if t >= -50 && t <= 150 && (h.CPUTemp == nil || t > *h.CPUTemp) {
					h.CPUTemp = &t
				}
			}
		}
	}
	if h.CPUTemp == nil {
		for _, p := range glob("/sys/class/thermal/thermal_zone*") {
			name := strings.ToLower(readText(p + "/type"))
			if strings.Contains(name, "cpu") || strings.Contains(name, "x86_pkg") {
				if v := readNumber(p + "/temp"); v != nil && *v >= -50000 && *v <= 150000 {
					h.CPUTemp = ptr(*v / 1000)
					break
				}
			}
		}
	}
	// DRM 的第一張可回報使用率的 GPU；不把沒有 busy_percent 的裝置顯示成 0%。
	for _, p := range glob("/sys/class/drm/card*/device") {
		if v := readNumber(p + "/gpu_busy_percent"); v != nil && *v >= 0 && *v <= 100 {
			h.GPUUtil = v
			h.GPUName = "GPU"
			used, total := readNumber(p+"/mem_info_vram_used"), readNumber(p+"/mem_info_vram_total")
			if used != nil && total != nil && *used >= 0 && *total > 0 && *total <= float64(MaxBytes) && *used <= *total {
				h.GPUMemUsed = ptr(int64(*used))
				h.GPUMemTotal = ptr(int64(*total))
			}
			for _, f := range glob(p + "/hwmon/hwmon*/temp1_input") {
				if v := readNumber(f); v != nil && *v >= -50000 && *v <= 150000 {
					h.GPUTemp = ptr(*v / 1000)
					break
				}
			}
			break
		}
	}
	for _, p := range glob("/sys/class/power_supply/*") {
		switch readText(p + "/type") {
		case "Mains", "USB", "USB_C":
			if v := readNumber(p + "/online"); v != nil {
				ac := *v == 1
				if h.AC == nil || ac {
					h.AC = &ac
				}
			}
		case "Battery":
			if h.BatteryPct == nil {
				if v := readNumber(p + "/capacity"); v != nil && *v >= 0 && *v <= 100 {
					h.BatteryPct = v
				}
				h.Charging = ptr(readText(p+"/status") == "Charging")
			}
		}
	}
	for _, f := range strings.Fields(strings.Split(readText("/proc/pressure/memory"), "\n")[0]) {
		if strings.HasPrefix(f, "avg10=") {
			if v, e := strconv.ParseFloat(strings.TrimPrefix(f, "avg10="), 64); e == nil && v >= 0 && v <= 100 {
				h.MemoryStall = &v
			}
		}
	}
	var swapTotal, swapFree int64
	var hasTotal, hasFree bool
	for _, line := range strings.Split(readText("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		v, e := strconv.ParseInt(f[1], 10, 64)
		if e != nil || v < 0 || v > MaxBytes/1024 {
			continue
		}
		switch f[0] {
		case "SwapTotal:":
			swapTotal = v * 1024
			hasTotal = true
		case "SwapFree:":
			swapFree = v * 1024
			hasFree = true
		}
	}
	if hasTotal && hasFree && swapTotal >= swapFree {
		h.SwapUsed = ptr(swapTotal - swapFree)
	}
	// PSI 是停頓比例，不能拿來假裝 OS 的 normal/warning/critical 分級。
	read, write, valid := diskBytes()
	hardwareDisk.Lock()
	now := time.Now()
	if valid && !hardwareDisk.at.IsZero() && read >= hardwareDisk.read && write >= hardwareDisk.write {
		h.DiskRead = ptr(Rate(hardwareDisk.read, read, now.Sub(hardwareDisk.at)))
		h.DiskWrite = ptr(Rate(hardwareDisk.write, write, now.Sub(hardwareDisk.at)))
	}
	if valid {
		hardwareDisk.read, hardwareDisk.write, hardwareDisk.at = read, write, now
	} else {
		hardwareDisk.at = time.Time{}
	}
	hardwareDisk.Unlock()
	return h
}
func glob(p string) []string { files, _ := filepath.Glob(p); return files }
func diskBytes() (int64, int64, bool) {
	valid := false
	var r, w int64
	for _, p := range glob("/sys/block/*/stat") {
		name := filepath.Base(filepath.Dir(p))
		if strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "ram") || strings.HasPrefix(name, "dm-") {
			continue
		}
		f := strings.Fields(readText(p))
		if len(f) < 7 {
			continue
		}
		a, e1 := strconv.ParseInt(f[2], 10, 64)
		b, e2 := strconv.ParseInt(f[6], 10, 64)
		if e1 == nil && e2 == nil && a >= 0 && b >= 0 && a < MaxBytes/512 && b < MaxBytes/512 {
			valid = true
			r += a * 512
			w += b * 512
		}
	}
	return r, w, valid
}
