//go:build windows

package sysstat

import (
	"context"
	"encoding/json"
	"os/exec"
	"syscall"
	"time"
	"unsafe"
)

// Windows 的選填感測器只讀系統既有的 WMI，沒有監測軟體時保留未知值。
func readHardware() *Hardware {
	h := &Hardware{SensorNote: "溫度、風扇與功耗需已有 LibreHardwareMonitor 或 OpenHardwareMonitor"}
	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	if ok, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&ms))); ok != 0 {
		h.MemoryPressure = "normal"
		if ms.MemoryLoad >= 80 {
			h.MemoryPressure = "warning"
		}
		if ms.MemoryLoad >= 95 {
			h.MemoryPressure = "critical"
		}
	}
	var power struct {
		AC, Flag, Percent, Reserved byte
		Life, Full                  uint32
	}
	if ok, _, _ := modKernel32.NewProc("GetSystemPowerStatus").Call(uintptr(unsafe.Pointer(&power))); ok != 0 {
		if power.AC <= 1 {
			h.AC = ptr(power.AC == 1)
		}
		if power.Flag != 255 && power.Flag&128 == 0 && power.Percent <= 100 {
			h.BatteryPct = ptr(float64(power.Percent))
			h.Charging = ptr(power.Flag&8 != 0)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoLogo", "-NoProfile", "-NonInteractive", "-Command", windowsHardwareScript)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000}
	cmd.WaitDelay = 200 * time.Millisecond
	var out limitedOutput
	cmd.Stdout = &out
	if cmd.Run() == nil {
		var v Hardware
		if json.Unmarshal(out.Bytes(), &v) == nil && ValidateHardware(&v) {
			v.AC, v.BatteryPct, v.Charging, v.MemoryPressure, v.SensorNote = h.AC, h.BatteryPct, h.Charging, h.MemoryPressure, h.SensorNote
			h = &v
		}
	}
	return h
}

const windowsHardwareScript = `
$ErrorActionPreference='SilentlyContinue'
[Console]::OutputEncoding=[System.Text.UTF8Encoding]::new($false)
$r=@{}
$p=Get-CimInstance Win32_PageFileUsage
if($p){$r.swapUsed=[long](($p|Measure-Object CurrentUsage -Sum).Sum*1MB)}
$d=Get-CimInstance Win32_PerfFormattedData_PerfDisk_PhysicalDisk -Filter "Name='_Total'"
if($d){$r.diskRead=[long]$d.DiskReadBytesPersec;$r.diskWrite=[long]$d.DiskWriteBytesPersec}
$g=Get-CimInstance Win32_VideoController|Select-Object -First 1
if($g){$r.gpuName=$g.Name}
$u=Get-CimInstance Win32_PerfFormattedData_GPUPerformanceCounters_GPUEngine|Where-Object {$_.Name -like '*engtype_3D'}|Measure-Object UtilizationPercentage -Sum
if($u.Count -gt 0){$r.gpuUtil=[math]::Min(100,[double]$u.Sum)}
$r.processes=@(Get-CimInstance Win32_PerfFormattedData_PerfProc_Process|Where-Object {$_.Name -ne '_Total' -and $_.Name -ne 'Idle'}|Sort-Object PercentProcessorTime -Descending|Select-Object -First 5|ForEach-Object {@{name=$_.Name;cpu=[double]$_.PercentProcessorTime;memBytes=[long]$_.WorkingSetPrivate}})
foreach($ns in @('root/LibreHardwareMonitor','root/OpenHardwareMonitor')){
 $s=Get-CimInstance -Namespace $ns -ClassName Sensor
 if(!$s){continue}
 $cpu=$s|Where-Object {$_.SensorType -eq 'Temperature' -and $_.Parent -match '/(intelcpu|amdcpu)/'}|Sort-Object Value -Descending|Select-Object -First 1
 $gpu=$s|Where-Object {$_.SensorType -eq 'Temperature' -and $_.Parent -match '/gpu'}|Sort-Object Value -Descending|Select-Object -First 1
 if($cpu){$r.cpuTemp=[double]$cpu.Value};if($gpu){$r.gpuTemp=[double]$gpu.Value}
 $r.fans=@($s|Where-Object {$_.SensorType -eq 'Fan'}|Select-Object -First 8|ForEach-Object {@{name=$_.Name;rpm=[double]$_.Value}})
 break
}
ConvertTo-Json -InputObject $r -Depth 5 -Compress
`
