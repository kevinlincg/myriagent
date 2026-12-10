//go:build !unix

package agent

import "os"

// 目前的 Go 版只支援 macOS/Linux；其他平台沒有等價守門員時不提供遠端檔案。
func openMediaBeneath(root, rel string) (*os.File, error) { return nil, os.ErrPermission }
