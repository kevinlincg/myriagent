//go:build !unix

package hubserver

import "os"

// 只支援 Linux 與 macOS；其他平台不鎖（能編譯即可）
func acquireLock(string) (*os.File, error) { return nil, nil }

func serviceRunning(string) bool { return false }
