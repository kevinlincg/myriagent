//go:build darwin

package sysstat

import (
	"encoding/binary"
	"encoding/json"
	"golang.org/x/sys/unix"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

func sensorHelper() string {
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "myriagent-sensors")
		if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() && st.Mode()&0111 != 0 {
			return p
		}
	}
	return ""
}

var darwinDisk struct {
	sync.Mutex
	read, write int64
	at          time.Time
}

func readHardware() *Hardware {
	h := &Hardware{}
	if helper := sensorHelper(); helper != "" {
		if b, err := hardwareCommand(helper); err == nil {
			var v Hardware
			if json.Unmarshal(b, &v) == nil && ValidateHardware(&v) {
				h = &v
				var counters struct {
					Read  *int64 `json:"diskReadBytes"`
					Write *int64 `json:"diskWriteBytes"`
				}
				if json.Unmarshal(b, &counters) == nil && counters.Read != nil && counters.Write != nil {
					darwinDisk.Lock()
					now := time.Now()
					if !darwinDisk.at.IsZero() {
						h.DiskRead = ptr(Rate(darwinDisk.read, *counters.Read, now.Sub(darwinDisk.at)))
						h.DiskWrite = ptr(Rate(darwinDisk.write, *counters.Write, now.Sub(darwinDisk.at)))
					}
					darwinDisk.read, darwinDisk.write, darwinDisk.at = *counters.Read, *counters.Write, now
					darwinDisk.Unlock()
				}
			} else {
				h.SensorNote = "感測器回傳無效資料"
			}
		} else {
			h.SensorNote = "感測器暫時無法讀取"
		}
	} else {
		h.SensorNote = "此版本未安裝硬體感測器"
	}
	// 已有的可選 macmon 不需要 sudo；找不到時保留原生感測器資料。
	macmon, _ := exec.LookPath("macmon")
	if macmon == "" {
		for _, p := range []string{"/opt/homebrew/bin/macmon", "/usr/local/bin/macmon"} {
			if st, e := os.Stat(p); e == nil && st.Mode().IsRegular() {
				macmon = p
				break
			}
		}
	}
	if macmon != "" && (h.CPUTemp == nil || h.GPUTemp == nil || h.GPUUtil == nil || h.PowerWatts == nil) {
		if b, e := hardwareCommand(macmon, "pipe", "-s", "1", "--soc-info"); e == nil {
			_ = ParseMacmon(b, h)
		}
	}
	if level, e := unix.SysctlUint32("kern.memorystatus_vm_pressure_level"); e == nil {
		switch level {
		case 1:
			h.MemoryPressure = "normal"
		case 2:
			h.MemoryPressure = "warning"
		case 4:
			h.MemoryPressure = "critical"
		}
	}
	if b, e := hardwareCommand("/usr/bin/pmset", "-g", "batt"); e == nil {
		parsePMSet(string(b), h)
	}
	if b, e := unix.SysctlRaw("vm.swapusage"); e == nil && len(b) >= 24 {
		used := binary.LittleEndian.Uint64(b[16:24])
		if used <= uint64(MaxBytes) {
			h.SwapUsed = ptr(int64(used))
		}
	}
	h.Processes = readProcesses()
	return h
}

var batteryPattern = regexp.MustCompile(`(\d+)%`)

func parsePMSet(s string, h *Hardware) {
	if strings.Contains(s, "AC Power") {
		h.AC = ptr(true)
	} else if strings.Contains(s, "Battery Power") {
		h.AC = ptr(false)
	}
	if m := batteryPattern.FindStringSubmatch(s); len(m) > 1 {
		if v, e := strconv.ParseFloat(m[1], 64); e == nil && v <= 100 {
			h.BatteryPct = &v
			h.Charging = ptr(strings.Contains(s, "; charging;"))
		}
	}
}
