//go:build windows

package agent

import "github.com/kevinlincg/myriagent/internal/procs"

func launchProcStart(pid int) (int64, bool) {
	return procs.StartTime(pid)
}
