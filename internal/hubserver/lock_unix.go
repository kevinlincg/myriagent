//go:build unix

package hubserver

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

// acquireLock：同一個資料夾只能有一個 hub 在跑（<資料夾>/hub.lock 的 flock；程序結束時系統自動放開）
func acquireLock(data string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(data, "hub.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errAlreadyRunning
		}
		return nil, err
	}
	return f, nil
}

// serviceRunning：鎖被別的程序拿著＝服務正在跑
func serviceRunning(data string) bool {
	f, err := acquireLock(data)
	if err != nil {
		return errors.Is(err, errAlreadyRunning)
	}
	_ = f.Close()
	return false
}
