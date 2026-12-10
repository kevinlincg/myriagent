//go:build !unix

package hubserver

// diskFree：這個平台量不到（回 -1＝不擋）
func diskFree(string) int64 { return -1 }
