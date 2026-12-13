//go:build windows

package agent

import (
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// folderOnNetworkFS：UNC 路徑或網路磁碟機（DRIVE_REMOTE）
func folderOnNetworkFS(path string) bool {
	if strings.HasPrefix(path, `\\`) {
		return true
	}
	vol := filepath.VolumeName(path)
	if vol == "" {
		return false
	}
	ptr, err := syscall.UTF16PtrFromString(vol + `\`)
	if err != nil {
		return false
	}
	return windows.GetDriveType(ptr) == windows.DRIVE_REMOTE
}
