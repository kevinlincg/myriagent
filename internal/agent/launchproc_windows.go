//go:build windows

package agent

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/procs"
)

// launchProcess：執行列開的一個程序（連同它開出的子程序）
type launchProcess interface {
	Done() <-chan struct{}
	Code() int
	Kill()
	Suspend() bool
	Resume() bool
	Processes() []launchProcRef
	Close()
}

// launchStarter：開程序
type launchStarter interface {
	Build(cmd launchCommand, onLine func(string)) (launchProcess, error)
	Run(cmd launchCommand, logPath string, onLine func(string)) (launchProcess, error)
	RunAttached(cmd launchCommand, onLine func(string)) (launchProcess, error)
	Reattach(procs []launchProcRef, logPath string, onLine func(string)) launchProcess
}

func defaultLaunchStarter() launchStarter { return windowsLaunchStarter{} }

func launchFileExists(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

type windowsLaunchStarter struct{}

func (windowsLaunchStarter) Build(cmd launchCommand, onLine func(string)) (launchProcess, error) {
	return startWindowsLaunch(cmd, "", onLine)
}

func (windowsLaunchStarter) RunAttached(cmd launchCommand, onLine func(string)) (launchProcess, error) {
	return startWindowsLaunch(cmd, "", onLine)
}

func (windowsLaunchStarter) Run(cmd launchCommand, logPath string, onLine func(string)) (launchProcess, error) {
	return startWindowsLaunch(cmd, logPath, onLine)
}

func (windowsLaunchStarter) Reattach(refs []launchProcRef, logPath string, onLine func(string)) launchProcess {
	if len(refs) == 0 || !procs.Alive(refs[0].Pid, refs[0].Created) {
		return nil
	}
	p := &windowsLaunch{root: refs[0], logPath: logPath, done: make(chan struct{}), stop: make(chan struct{})}
	go p.followReattached(&launchLineSplitter{onLine: onLine})
	return p
}

type windowsLaunch struct {
	cmd      *exec.Cmd
	root     launchProcRef
	logPath  string
	done     chan struct{}
	code     int
	stop     chan struct{}
	stopOnce sync.Once
	position int64
}

func startWindowsLaunch(lc launchCommand, logPath string, onLine func(string)) (launchProcess, error) {
	exe, err := exec.LookPath(lc.File)
	if err != nil {
		return nil, fmt.Errorf("找不到 %s（不在 PATH 上）", lc.File)
	}
	c := exec.Command(exe, lc.Args...)
	c.Dir = lc.Dir
	c.Env = append(os.Environ(), "DOTNET_NOLOGO=1")
	setProcGroup(c)

	var outR, outW, errR, errW *os.File
	var logFile *os.File
	if logPath != "" {
		if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
			return nil, fmt.Errorf("開不了輸出檔 %s（%v）", logPath, err)
		}
		logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return nil, fmt.Errorf("開不了輸出檔 %s（%v）", logPath, err)
		}
		c.Stdout, c.Stderr = logFile, logFile
	} else {
		outR, outW, err = os.Pipe()
		if err != nil {
			return nil, err
		}
		errR, errW, err = os.Pipe()
		if err != nil {
			outR.Close()
			outW.Close()
			return nil, err
		}
		c.Stdout, c.Stderr = outW, errW
	}
	startErr := c.Start()
	if logFile != nil {
		logFile.Close()
	}
	if outW != nil {
		outW.Close()
	}
	if errW != nil {
		errW.Close()
	}
	if startErr != nil {
		if outR != nil {
			outR.Close()
		}
		if errR != nil {
			errR.Close()
		}
		return nil, fmt.Errorf("找不到或無法執行 %s（%v）", lc.File, startErr)
	}
	created, _ := procs.StartTime(c.Process.Pid)
	p := &windowsLaunch{
		cmd:     c,
		root:    launchProcRef{Pid: c.Process.Pid, Created: created},
		logPath: logPath,
		done:    make(chan struct{}),
		stop:    make(chan struct{}),
	}
	if logPath != "" {
		go p.waitAndFollowLog(c, &launchLineSplitter{onLine: onLine})
		return p, nil
	}
	pumps := make(chan struct{}, 2)
	for _, r := range []*os.File{outR, errR} {
		go func(r *os.File) {
			buf := make([]byte, 8192)
			s := &launchLineSplitter{onLine: onLine}
			for {
				n, rerr := r.Read(buf)
				if n > 0 {
					s.feed(buf[:n])
				}
				if rerr != nil {
					break
				}
			}
			s.flush()
			r.Close()
			pumps <- struct{}{}
		}(r)
	}
	go func() {
		_ = c.Wait()
		timeout := time.After(launchOutputDrainTimeout)
		for i := 0; i < 2; i++ {
			select {
			case <-pumps:
			case <-timeout:
				i = 2
			}
		}
		if c.ProcessState != nil {
			p.code = c.ProcessState.ExitCode()
		} else {
			p.code = -1
		}
		close(p.done)
	}()
	return p, nil
}

func (p *windowsLaunch) waitAndFollowLog(c *exec.Cmd, s *launchLineSplitter) {
	waitDone := make(chan int, 1)
	go func() {
		_ = c.Wait()
		code := -1
		if c.ProcessState != nil {
			code = c.ProcessState.ExitCode()
		}
		waitDone <- code
	}()
	t := time.NewTicker(launchLogPollInterval)
	defer t.Stop()
	for {
		p.readLog(s)
		select {
		case code := <-waitDone:
			p.readLog(s)
			s.flush()
			p.code = code
			close(p.done)
			return
		case <-p.stop:
			return
		case <-t.C:
		}
	}
}

func (p *windowsLaunch) followReattached(s *launchLineSplitter) {
	t := time.NewTicker(launchLogPollInterval)
	defer t.Stop()
	for {
		p.readLog(s)
		if !procs.Alive(p.root.Pid, p.root.Created) {
			p.readLog(s)
			s.flush()
			close(p.done)
			return
		}
		select {
		case <-p.stop:
			return
		case <-t.C:
		}
	}
}

func (p *windowsLaunch) readLog(s *launchLineSplitter) {
	if p.logPath == "" {
		return
	}
	f, err := os.Open(p.logPath)
	if err != nil {
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return
	}
	if fi.Size() < p.position {
		p.position = 0
	}
	if fi.Size() == p.position {
		return
	}
	if _, err := f.Seek(p.position, io.SeekStart); err != nil {
		return
	}
	buf := make([]byte, 65536)
	for {
		n, err := f.Read(buf)
		if n > 0 {
			s.feed(buf[:n])
			p.position += int64(n)
		}
		if err != nil {
			break
		}
	}
}

func (p *windowsLaunch) Done() <-chan struct{} { return p.done }
func (p *windowsLaunch) Code() int             { return p.code }
func (p *windowsLaunch) Kill() {
	if p.cmd != nil {
		killGroup(p.cmd)
	} else {
		procs.KillTree(p.root.Pid, p.root.Created)
	}
}
func (p *windowsLaunch) Suspend() bool { return false }
func (p *windowsLaunch) Resume() bool  { return false }
func (p *windowsLaunch) Processes() []launchProcRef {
	if p.logPath == "" || !procs.Alive(p.root.Pid, p.root.Created) {
		return nil
	}
	return []launchProcRef{p.root}
}
func (p *windowsLaunch) Close() {
	p.stopOnce.Do(func() { close(p.stop) })
	if p.logPath == "" && p.cmd != nil {
		killGroup(p.cmd)
	}
}
