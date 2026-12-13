//go:build darwin || linux

package acp

import (
	"os/exec"
	"syscall"
	"time"
)

func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateProcGroup(cmd *exec.Cmd, done <-chan struct{}) {
	p := cmd.Process
	if p == nil {
		return
	}
	_ = syscall.Kill(-p.Pid, syscall.SIGTERM)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}

func killProcGroupNow(cmd *exec.Cmd) {
	if p := cmd.Process; p != nil {
		_ = syscall.Kill(-p.Pid, syscall.SIGKILL)
	}
}
