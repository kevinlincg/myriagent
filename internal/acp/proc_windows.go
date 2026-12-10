//go:build windows

package acp

import (
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

func setProcGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP,
		HideWindow:    true,
	}
}

func terminateProcGroup(cmd *exec.Cmd, done <-chan struct{}) {
	killProcGroupNow(cmd)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func killProcGroupNow(cmd *exec.Cmd) {
	p := cmd.Process
	if p == nil {
		return
	}
	tk := exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(p.Pid))
	tk.SysProcAttr = &syscall.SysProcAttr{HideWindow: true}
	_ = tk.Run()
	_ = p.Kill()
}
