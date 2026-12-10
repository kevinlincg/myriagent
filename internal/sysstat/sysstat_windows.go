//go:build windows

package sysstat

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var (
	modKernel32             = windows.NewLazySystemDLL("kernel32.dll")
	procGetSystemTimes      = modKernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatus  = modKernel32.NewProc("GlobalMemoryStatusEx")
	procGetTickCount64      = modKernel32.NewProc("GetTickCount64")
	procGetLogicalDrives    = modKernel32.NewProc("GetLogicalDrives")
	modIphlpapi             = windows.NewLazySystemDLL("iphlpapi.dll")
	procGetIfTable          = modIphlpapi.NewProc("GetIfTable")
)

func readCPUName() string {
	k, err := registry.OpenKey(registry.LOCAL_MACHINE, `HARDWARE\DESCRIPTION\System\CentralProcessor\0`, registry.QUERY_VALUE)
	if err != nil {
		return ""
	}
	defer k.Close()
	v, _, err := k.GetStringValue("ProcessorNameString")
	if err != nil {
		return ""
	}
	return v
}

func filetimeToUint64(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func readCPUTimes() (CPUTimes, bool) {
	var idle, kernel, user windows.Filetime
	r1, _, _ := procGetSystemTimes.Call(
		uintptr(unsafe.Pointer(&idle)),
		uintptr(unsafe.Pointer(&kernel)),
		uintptr(unsafe.Pointer(&user)),
	)
	if r1 == 0 {
		return CPUTimes{}, false
	}
	return CPUTimes{
		Idle:   filetimeToUint64(idle),
		Kernel: filetimeToUint64(kernel),
		User:   filetimeToUint64(user),
	}, true
}

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

func readMemory() (used, total int64, ok bool) {
	var ms memoryStatusEx
	ms.Length = uint32(unsafe.Sizeof(ms))
	r1, _, _ := procGlobalMemoryStatus.Call(uintptr(unsafe.Pointer(&ms)))
	if r1 == 0 || ms.TotalPhys == 0 {
		return 0, 0, false
	}
	t := int64(ms.TotalPhys)
	u := int64(ms.TotalPhys - ms.AvailPhys)
	return u, t, true
}

func readUptime() (int64, bool) {
	r1, _, _ := procGetTickCount64.Call()
	if r1 == 0 {
		return 0, false
	}
	return int64(r1 / 1000), true
}

func readDisks() []Disk {
	mask, _, _ := procGetLogicalDrives.Call()
	if mask == 0 {
		return nil
	}
	var disks []Disk
	for i := 0; i < 26; i++ {
		if mask&(1<<uint(i)) == 0 {
			continue
		}
		drive := fmt.Sprintf("%c:\\", 'A'+i)
		ptr, err := syscall.UTF16PtrFromString(drive)
		if err != nil {
			continue
		}
		if windows.GetDriveType(ptr) != windows.DRIVE_FIXED {
			continue
		}
		var freeAvail, totalBytes, totalFree uint64
		if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &totalBytes, &totalFree); err != nil {
			continue
		}
		label := fmt.Sprintf("%c:", 'A'+i)
		disks = addDisk(disks, label, int64(totalBytes), int64(totalFree), 0)
	}
	return disks
}

// MIB_IFROW（iphlpapi.GetIfTable 回傳的介面列）
type mibIfRow struct {
	Name            [256]uint16
	Index           uint32
	Type            uint32
	Mtu             uint32
	Speed           uint32
	PhysAddrLen     uint32
	PhysAddr        [8]byte
	AdminStatus     uint32
	OperStatus      uint32
	LastChange      uint32
	InOctets        uint32
	InUcastPkts     uint32
	InNUcastPkts    uint32
	InDiscards      uint32
	InErrors        uint32
	InUnknownProtos uint32
	OutOctets       uint32
	OutUcastPkts    uint32
	OutNUcastPkts   uint32
	OutDiscards     uint32
	OutErrors       uint32
	OutQLen         uint32
	DescrLen        uint32
	Descr           [256]byte
}

const (
	ifTypeSoftwareLoopback = 24
	ifTypeTunnel           = 131
)

type netReader struct{}

func newNetReader() *netReader { return &netReader{} }

func (*netReader) read() (rx, tx int64, ok bool) {
	var size uint32
	r1, _, _ := procGetIfTable.Call(0, uintptr(unsafe.Pointer(&size)), 0)
	if r1 != uintptr(windows.ERROR_INSUFFICIENT_BUFFER) || size < 4 {
		return 0, 0, false
	}
	buf := make([]byte, size)
	r1, _, _ = procGetIfTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0)
	if r1 != 0 {
		return 0, 0, false
	}
	count := int(*(*uint32)(unsafe.Pointer(&buf[0])))
	rowSize := int(unsafe.Sizeof(mibIfRow{}))
	maxRows := (len(buf) - 4) / rowSize
	if count > maxRows {
		count = maxRows
	}
	if count <= 0 {
		return 0, 0, true
	}
	rows := unsafe.Slice((*mibIfRow)(unsafe.Pointer(&buf[4])), count)
	var sumRx, sumTx int64
	for i := range rows {
		row := &rows[i]
		if row.Type == ifTypeSoftwareLoopback || row.Type == ifTypeTunnel || row.PhysAddrLen == 0 {
			continue
		}
		sumRx += int64(row.InOctets)
		sumTx += int64(row.OutOctets)
	}
	return sumRx, sumTx, true
}
