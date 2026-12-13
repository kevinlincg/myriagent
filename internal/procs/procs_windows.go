//go:build windows

package procs

import (
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	modPsapi               = windows.NewLazySystemDLL("psapi.dll")
	procGetProcessMemory   = modPsapi.NewProc("GetProcessMemoryInfo")
	modKernel32            = windows.NewLazySystemDLL("kernel32.dll")
	procGetProcessIo       = modKernel32.NewProc("GetProcessIoCounters")
)

const stillActive = 259

func killPID(pid int) error {
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}

// List：透過 Toolhelp32 快照列出程序
func List() ([]Proc, error) {
	snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(snap)

	var pe windows.ProcessEntry32
	pe.Size = uint32(unsafe.Sizeof(pe))
	if err := windows.Process32First(snap, &pe); err != nil {
		return nil, err
	}
	var out []Proc
	for {
		pid := int(pe.ProcessID)
		if start, ok := StartTime(pid); ok {
			out = append(out, Proc{
				Pid:   pid,
				Ppid:  int(pe.ParentProcessID),
				Start: start,
				Name:  windows.UTF16ToString(pe.ExeFile[:]),
			})
		}
		if err := windows.Process32Next(snap, &pe); err != nil {
			break
		}
	}
	return out, nil
}

// StartTime：程序的建立時間（Unix 微秒）；不在或已結束回 false
func StartTime(pid int) (int64, bool) {
	if pid <= 0 {
		return 0, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return 0, false
	}
	defer windows.CloseHandle(h)
	var exitCode uint32
	if err := windows.GetExitCodeProcess(h, &exitCode); err != nil || exitCode != stillActive {
		return 0, false
	}
	var ctime, etime, ktime, utime windows.Filetime
	if err := windows.GetProcessTimes(h, &ctime, &etime, &ktime, &utime); err != nil {
		return 0, false
	}
	return ctime.Nanoseconds() / 1000, true
}

func zombie(pid int) bool { return false }

// Inspect：Windows 不讀跨程序 PEB 環境變數，回傳空結果並標示 EnvHidden
func Inspect(pid int) (Info, bool) {
	if _, ok := StartTime(pid); !ok {
		return Info{}, false
	}
	exe := ExePath(pid)
	var args []string
	if exe != "" {
		args = []string{exe}
	}
	return Info{Args: args, EnvHidden: true}, true
}

// ExePath：執行檔完整路徑；讀不到回空字串
func ExePath(pid int) string {
	if pid <= 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 1024)
	n := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &n); err != nil {
		return ""
	}
	return windows.UTF16ToString(buf[:n])
}

func Cwd(pid int) string { return "" }

func Responsible(pid int) int { return -1 }

type processMemoryCountersEx struct {
	CB                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
	PrivateUsage               uintptr
}

type ioCounters struct {
	ReadOperationCount  uint64
	WriteOperationCount uint64
	OtherOperationCount uint64
	ReadTransferCount   uint64
	WriteTransferCount  uint64
	OtherTransferCount  uint64
}

func filetimeTo100ns(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

// ReadUsage：累計 CPU、記憶體（PrivateUsage）與磁碟 I/O
func ReadUsage(pid int) (Usage, bool) {
	if pid <= 0 {
		return Usage{}, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return Usage{}, false
	}
	defer windows.CloseHandle(h)
	var ctime, etime, ktime, utime windows.Filetime
	if err := windows.GetProcessTimes(h, &ctime, &etime, &ktime, &utime); err != nil {
		return Usage{}, false
	}
	u := Usage{CPUNs: (filetimeTo100ns(ktime) + filetimeTo100ns(utime)) * 100}
	var pmc processMemoryCountersEx
	pmc.CB = uint32(unsafe.Sizeof(pmc))
	if r1, _, _ := procGetProcessMemory.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.CB)); r1 != 0 {
		if pmc.PrivateUsage > 0 {
			u.Mem = uint64(pmc.PrivateUsage)
		} else {
			u.Mem = uint64(pmc.WorkingSetSize)
		}
	}
	var io ioCounters
	if r1, _, _ := procGetProcessIo.Call(uintptr(h), uintptr(unsafe.Pointer(&io))); r1 != 0 {
		u.Disk = io.ReadTransferCount + io.WriteTransferCount
	}
	return u, true
}

func IsGUIPath(path string) bool { return false }
