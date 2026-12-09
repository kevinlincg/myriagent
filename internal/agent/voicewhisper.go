package agent

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

// 語音訊息的轉文字（C# 的 Voice/WhisperVoiceTranscriber.cs）：以本機的 faster-whisper 辨識——第一則語音時啟動一個常駐的 Python 程序
// （python3 -X utf8 -u whisper_worker_v1.py，腳本由這裡寫到工作資料夾），載入模型（有 GPU 用 large-v3、不行就 CPU 的 small）之後每行收一個請求；
// 錄音由 ffmpeg 解碼成 16 kHz 單聲道交給模型。閒置 10 分鐘就結束。
// 這台要有 python3（裝了 faster-whisper、numpy）與 ffmpeg 才能辨識；沒有就回說明（怎麼裝），不會假裝辨識出內容。
// macOS 沒有 CUDA：腳本先試 GPU 失敗後自動改用 CPU 的 small。

// voiceTranscript：一則錄音的逐字稿與長度（秒；讀不到是 0）
type voiceTranscript struct {
	Text    string
	Seconds float64
}

// voiceTranscribeError：辨識失敗；訊息是給人看的說明
type voiceTranscribeError struct{ msg string }

func (e *voiceTranscribeError) Error() string { return e.msg }

func voiceFail(format string, a ...any) error {
	return &voiceTranscribeError{fmt.Sprintf(format, a...)}
}

// voiceTranscriber：語音訊息的轉文字（中樞經它呼叫；測試換成假的，不跑 Python）。任何 goroutine 都可以呼叫
type voiceTranscriber interface {
	Transcribe(ctx context.Context, audioPath string) (voiceTranscript, error)
}

// whisperTranscriber：以常駐的 Python 程序辨識
type whisperTranscriber struct {
	dir string // 工作資料夾（放腳本）

	// 以下是測試的接縫
	findPython func() string                                // 找 python3；找不到回空字串
	findFfmpeg func() string                                // 找 ffmpeg；找不到回空字串
	command    func(python string, args []string) *exec.Cmd // 組出辨識程序的指令（測試換成假的執行檔）
	idleAfter  time.Duration
	firstWait  time.Duration
	nextWait   time.Duration

	mu       sync.Mutex
	worker   *whisperWorker
	nextID   int64
	cpuOnly  bool // 上一個程序沒等到 ready 就結束（顯示卡的程式庫讓程序當掉之類）：下一個只用 CPU
	disposed bool
	idleStop chan struct{}
}

type whisperWorker struct {
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	readyCh   chan struct{} // ready 或 fatal 來了（或程序結束）就關
	ready     voiceWorkerLine
	readyDone bool

	// 以下受 whisperTranscriber.mu 保護
	pending  map[int64]chan voiceWorkerLine
	exited   bool
	answered bool
	lastUsed time.Time

	stderr *tailBuffer
}

// tailBuffer：只留最後 n 位元組的寫入（stderr 的尾巴，失敗時給人看）
type tailBuffer struct {
	mu  sync.Mutex
	max int
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > t.max {
		t.buf = t.buf[len(t.buf)-t.max:]
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

func newWhisperTranscriber(dir string) *whisperTranscriber {
	w := &whisperTranscriber{
		dir:        dir,
		findPython: func() string { return findVoiceTool("python3", "python") },
		findFfmpeg: func() string { return findVoiceTool("ffmpeg") },
		command:    func(python string, args []string) *exec.Cmd { return exec.Command(python, args...) },
		idleAfter:  voiceIdleTimeout,
		firstWait:  voiceFirstRequestTimeout,
		nextWait:   voiceRequestTimeout,
		idleStop:   make(chan struct{}),
	}
	go w.idleLoop()
	return w
}

// findVoiceTool：先找 PATH，再找 macOS／Linux 常見的安裝位置（從選單或 launchd 啟動的程序 PATH 很短，Homebrew 的不在裡面）
func findVoiceTool(names ...string) string {
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p
		}
	}
	dirs := []string{"/opt/homebrew/bin", "/usr/local/bin", "/usr/bin"}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	for _, d := range dirs {
		for _, n := range names {
			p := filepath.Join(d, n)
			if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
				return p
			}
		}
	}
	return ""
}

func (t *whisperTranscriber) Transcribe(ctx context.Context, audioPath string) (voiceTranscript, error) {
	if strings.TrimSpace(audioPath) == "" {
		return voiceTranscript{}, voiceFail("沒有錄音檔")
	}
	result := make(chan voiceWorkerLine, 1)
	t.mu.Lock()
	if t.disposed {
		t.mu.Unlock()
		return voiceTranscript{}, voiceFail("語音辨識已關閉")
	}
	w := t.worker
	if w == nil || w.exited {
		var err error
		if w, err = t.startWorker(); err != nil {
			t.mu.Unlock()
			return voiceTranscript{}, err
		}
		t.worker = w
	}
	first := !w.answered
	t.nextID++
	id := t.nextID
	w.pending[id] = result
	w.lastUsed = time.Now()
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		delete(w.pending, id)
		w.lastUsed = time.Now()
		t.mu.Unlock()
	}()

	wait := t.nextWait
	if first {
		wait = t.firstWait
	}
	timeout := time.NewTimer(wait)
	defer timeout.Stop()
	timedOut := func() (voiceTranscript, error) {
		// 卡住的程序不再用（下一則重新啟動）
		log.Printf("語音辨識逾時（%.0f 秒），結束辨識程序", wait.Seconds())
		t.stopWorker(w)
		if first {
			return voiceTranscript{}, voiceFail("語音辨識逾時（第一次使用要載入或下載模型，請再試一次）")
		}
		return voiceTranscript{}, voiceFail("語音辨識逾時")
	}

	select {
	case <-w.readyCh:
	case <-timeout.C:
		return timedOut()
	case <-ctx.Done():
		return voiceTranscript{}, ctx.Err()
	}
	if w.ready.Event != "ready" {
		msg := w.ready.Error
		if msg == "" {
			msg = "語音辨識程序沒有啟動"
		}
		return voiceTranscript{}, voiceFail("%s", msg)
	}
	w.writeMu.Lock()
	_, err := io.WriteString(w.stdin, voiceRequestLine(id, audioPath)+"\n")
	w.writeMu.Unlock()
	if err != nil {
		return voiceTranscript{}, voiceFail("語音辨識程序沒有回應：%v", err)
	}
	select {
	case line := <-result:
		if !line.OK {
			reason := line.Error
			if reason == "" {
				reason = "原因不明"
			}
			return voiceTranscript{}, voiceFail("語音辨識失敗：%s", reason)
		}
		t.mu.Lock()
		w.answered = true
		t.mu.Unlock()
		return voiceTranscript{Text: line.Text, Seconds: line.Duration}, nil
	case <-timeout.C:
		return timedOut()
	case <-ctx.Done():
		return voiceTranscript{}, ctx.Err()
	}
}

// startWorker：持有 t.mu：找 Python 與 ffmpeg、寫腳本、啟動程序
func (t *whisperTranscriber) startWorker() (*whisperWorker, error) {
	python := t.findPython()
	if python == "" {
		return nil, voiceFail("這台電腦找不到 Python（語音訊息以本機的 faster-whisper 辨識；安裝 python3 並執行 pip3 install faster-whisper 後再試）")
	}
	ffmpeg := t.findFfmpeg()
	if ffmpeg == "" {
		hint := "安裝後再試"
		switch runtime.GOOS {
		case "darwin":
			hint = "用 Homebrew 執行 brew install ffmpeg 後再試"
		case "linux":
			hint = "用套件管理員安裝 ffmpeg 後再試"
		}
		return nil, voiceFail("這台電腦找不到 ffmpeg（語音訊息要用它讀錄音檔；%s）", hint)
	}
	if err := os.MkdirAll(t.dir, 0o755); err != nil {
		return nil, voiceFail("語音辨識程序啟動失敗：%v", err)
	}
	script := filepath.Join(t.dir, voiceScriptFileName)
	if old, err := os.ReadFile(script); err != nil || string(old) != voiceWorkerScript {
		if err := os.WriteFile(script, []byte(voiceWorkerScript), 0o644); err != nil {
			return nil, voiceFail("語音辨識程序啟動失敗：%v", err)
		}
	}
	args := []string{"-X", "utf8", "-u", script, "--ffmpeg", ffmpeg, "--gpu-model", voiceGPUModel, "--cpu-model", voiceCPUModel}
	if t.cpuOnly {
		args = append(args, "--cpu-only")
	}
	cmd := t.command(python, args)
	cmd.Dir = t.dir
	if cmd.Env == nil {
		cmd.Env = os.Environ()
	}
	cmd.Env = append(cmd.Env, "PYTHONIOENCODING=utf-8", "HF_HUB_DISABLE_TELEMETRY=1", "HF_HUB_DISABLE_PROGRESS_BARS=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, voiceFail("語音辨識程序啟動失敗：%v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, voiceFail("語音辨識程序啟動失敗：%v", err)
	}
	w := &whisperWorker{cmd: cmd, stdin: stdin, readyCh: make(chan struct{}), pending: map[int64]chan voiceWorkerLine{},
		lastUsed: time.Now(), stderr: &tailBuffer{max: 600}}
	cmd.Stderr = w.stderr
	if err := cmd.Start(); err != nil {
		return nil, voiceFail("語音辨識程序啟動失敗：%v", err)
	}
	log.Printf("語音辨識程序已啟動（PID %d%s）", cmd.Process.Pid, map[bool]string{true: "，只用 CPU"}[t.cpuOnly])
	go t.readLoop(w, stdout)
	return w, nil
}

// readLoop：讀程序的輸出（一行一個 JSON），讀完（程序結束）收尾
func (t *whisperTranscriber) readLoop(w *whisperWorker, stdout io.Reader) {
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		t.onLine(w, sc.Text())
	}
	_ = w.cmd.Wait()
	t.onExit(w)
}

func (w *whisperWorker) setReady(l voiceWorkerLine) {
	// 呼叫端持有 t.mu
	if w.readyDone {
		return
	}
	w.readyDone = true
	w.ready = l
	close(w.readyCh)
}

func (t *whisperTranscriber) onLine(w *whisperWorker, text string) {
	line, ok := voiceParseWorkerLine(text)
	if !ok {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case line.Event == "ready":
		log.Printf("語音辨識模型已載入（%s、%s）", line.Device, line.Model)
		w.setReady(line)
	case line.Event == "fatal":
		line.Error = voiceStartFailure(line.Error, "")
		w.setReady(line)
	case line.HasID:
		if ch := w.pending[line.ID]; ch != nil {
			select {
			case ch <- line:
			default:
			}
		}
	}
}

func (t *whisperTranscriber) onExit(w *whisperWorker) {
	tail := w.stderr.String()
	t.mu.Lock()
	defer t.mu.Unlock()
	w.exited = true
	// 沒等到 ready 也沒有說明就結束（顯示卡的程式庫讓程序當掉之類）：下一次只用 CPU
	if !w.readyDone && !t.disposed {
		t.cpuOnly = true
		log.Printf("語音辨識程序在載入模型前結束：%s", strings.TrimSpace(tail))
	}
	w.setReady(voiceWorkerLine{Event: "fatal", Error: voiceStartFailure("", tail)})
	msg := "語音辨識程序結束了"
	if s := strings.TrimSpace(tail); s != "" {
		msg += "：" + s
	}
	for _, ch := range w.pending {
		select {
		case ch <- voiceWorkerLine{Error: msg}:
		default:
		}
	}
	if t.worker == w {
		t.worker = nil
	}
}

// stopWorker：關掉 stdin 讓腳本的迴圈結束；3 秒內沒結束就殺掉
func (t *whisperTranscriber) stopWorker(w *whisperWorker) {
	t.mu.Lock()
	if t.worker == w {
		t.worker = nil
	}
	t.mu.Unlock()
	_ = w.stdin.Close()
	go func() {
		time.Sleep(3 * time.Second)
		if w.cmd.Process != nil {
			_ = w.cmd.Process.Kill()
		}
	}()
}

// idleLoop：每分鐘看一次，沒有在辨識、閒置超過 idleAfter 就結束程序
func (t *whisperTranscriber) idleLoop() {
	tick := time.NewTicker(time.Minute)
	defer tick.Stop()
	for {
		select {
		case <-t.idleStop:
			return
		case <-tick.C:
			t.stopIfIdle()
		}
	}
}

func (t *whisperTranscriber) stopIfIdle() {
	t.mu.Lock()
	w := t.worker
	idle := w != nil && !w.exited && len(w.pending) == 0 && time.Since(w.lastUsed) > t.idleAfter
	t.mu.Unlock()
	if idle {
		log.Printf("語音辨識程序閒置，結束以釋放記憶體")
		t.stopWorker(w)
	}
}

// dispose：app 結束時殺掉程序
func (t *whisperTranscriber) dispose() {
	t.mu.Lock()
	if t.disposed {
		t.mu.Unlock()
		return
	}
	t.disposed = true
	w := t.worker
	t.worker = nil
	close(t.idleStop)
	t.mu.Unlock()
	if w != nil && w.cmd.Process != nil {
		_ = w.cmd.Process.Kill()
	}
}
