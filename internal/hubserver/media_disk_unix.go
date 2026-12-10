//go:build unix

package hubserver

import "golang.org/x/sys/unix"

// diskFree：資料夾所在磁碟區的可用位元組（量不到回 -1）
func diskFree(dir string) int64 {
	var st unix.Statfs_t
	if unix.Statfs(dir, &st) != nil {
		return -1
	}
	return int64(st.Bavail) * int64(st.Bsize)
}
