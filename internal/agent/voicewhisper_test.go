package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// 假的辨識程序：測試執行檔在 MYRIAGENT_FAKE_CLI=voiceworker 時扮演 faster-whisper 的辨識程序（不載入任何模型、不碰麥克風與喇叭）。
// MYRIAGENT_VOICE_FAKE 決定劇本：ok（回 ready，每個請求回「第 n 則」）、fatal、die（印 stderr 就結束）、silent（ready 之後不回）、
// fail（請求都回失敗）、empty（回空的逐字稿）
func init() {
	fakeCLIs["voiceworker"] = func() {
		out := bufio.NewWriter(os.Stdout)
		mode := os.Getenv("MYRIAGENT_VOICE_FAKE")
		switch mode {
		case "fatal":
			emit(out, map[string]any{"event": "fatal", "error": "faster-whisper 沒有安裝：ModuleNotFoundError"})
			return
		case "die":
			os.Stderr.WriteString("Segmentation fault (fake)\n")
			os.Exit(139)
		}
		emit(out, map[string]any{"event": "ready", "device": "cpu", "model": "small"})
		in := bufio.NewScanner(os.Stdin)
		n := 0
		for in.Scan() {
			var req struct {
				ID   int64  `json:"id"`
				Path string `json:"path"`
			}
			if json.Unmarshal(in.Bytes(), &req) != nil {
				continue
			}
			n++
			switch mode {
			case "silent":
			case "fail":
				emit(out, map[string]any{"id": req.ID, "ok": false, "error": "ffmpeg 讀不了錄音檔"})
			case "empty":
				emit(out, map[string]any{"id": req.ID, "ok": true, "text": "  ", "duration": 1.0})
			default:
				emit(out, map[string]any{"id": req.ID, "ok": true, "text": "第 " + string(rune('0'+n)) + " 則 " + filepath.Base(req.Path), "duration": 3.2})
			}
		}
	}
}

// newFakeWhisper：把辨識程序換成假的測試執行檔；回傳的 args 記下每次啟動的參數
func newFakeWhisper(t *testing.T, mode string) (*whisperTranscriber, *[][]string) {
	t.Helper()
	w := newWhisperTranscriber(t.TempDir())
	t.Cleanup(w.dispose)
	var mu sync.Mutex
	launches := &[][]string{}
	w.findPython = func() string { return os.Args[0] }
	w.findFfmpeg = func() string { return "/fake/ffmpeg" }
	w.command = func(python string, args []string) *exec.Cmd {
		mu.Lock()
		*launches = append(*launches, args)
		mu.Unlock()
		cmd := exec.Command(python)
		cmd.Env = append(os.Environ(), "MYRIAGENT_FAKE_CLI=voiceworker", "MYRIAGENT_VOICE_FAKE="+mode)
		return cmd
	}
	return w, launches
}

func TestWhisperTranscribeOK(t *testing.T) {
	w, launches := newFakeWhisper(t, "ok")
	ctx := context.Background()
	a, err := w.Transcribe(ctx, "/x/語音訊息_a.weba")
	if err != nil || a.Text != "第 1 則 語音訊息_a.weba" || a.Seconds != 3.2 {
		t.Fatalf("第一則：%+v %v", a, err)
	}
	b, err := w.Transcribe(ctx, "/x/語音訊息_b.weba")
	if err != nil || b.Text != "第 2 則 語音訊息_b.weba" {
		t.Fatalf("第二則（同一個程序）：%+v %v", b, err)
	}
	if len(*launches) != 1 {
		t.Fatalf("常駐：只該啟動一次，實際 %d 次", len(*launches))
	}
	args := strings.Join((*launches)[0], " ")
	for _, must := range []string{"-X utf8 -u", voiceScriptFileName, "--ffmpeg /fake/ffmpeg", "--gpu-model large-v3", "--cpu-model small"} {
		if !strings.Contains(args, must) {
			t.Errorf("啟動參數缺「%s」：%s", must, args)
		}
	}
	if strings.Contains(args, "--cpu-only") {
		t.Fatal("第一次不該限制 CPU")
	}
	if body, err := os.ReadFile(filepath.Join(w.dir, voiceScriptFileName)); err != nil || string(body) != voiceWorkerScript {
		t.Fatalf("腳本沒寫進工作資料夾：%v", err)
	}
}

func TestWhisperConcurrentRequests(t *testing.T) {
	w, _ := newFakeWhisper(t, "ok")
	var wg sync.WaitGroup
	got := make([]string, 6)
	for i := range got {
		wg.Add(1)
		go func() {
			defer wg.Done()
			tr, err := w.Transcribe(context.Background(), "/x/語音訊息_"+string(rune('a'+i))+".weba")
			if err != nil {
				got[i] = "錯誤：" + err.Error()
				return
			}
			got[i] = tr.Text
		}()
	}
	wg.Wait()
	for i, s := range got {
		if !strings.HasSuffix(s, "語音訊息_"+string(rune('a'+i))+".weba") {
			t.Errorf("第 %d 個拿到別人的結果或失敗：%q", i, s)
		}
	}
}

func TestWhisperMissingTools(t *testing.T) {
	w, _ := newFakeWhisper(t, "ok")
	w.findPython = func() string { return "" }
	_, err := w.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || !strings.Contains(err.Error(), "找不到 Python") || !strings.Contains(err.Error(), "faster-whisper") {
		t.Fatalf("沒有 Python 要說清楚：%v", err)
	}
	w.findPython = func() string { return os.Args[0] }
	w.findFfmpeg = func() string { return "" }
	_, err = w.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || !strings.Contains(err.Error(), "找不到 ffmpeg") {
		t.Fatalf("沒有 ffmpeg 要說清楚：%v", err)
	}
	if _, err := w.Transcribe(context.Background(), "  "); err == nil {
		t.Fatal("沒有路徑要失敗")
	}
}

func TestWhisperFatalAndDie(t *testing.T) {
	w, launches := newFakeWhisper(t, "fatal")
	_, err := w.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || !strings.Contains(err.Error(), "pip3 install faster-whisper") {
		t.Fatalf("fatal 要說怎麼裝：%v", err)
	}
	// 程序在載入模型前就結束：下一次只用 CPU
	w2, launches2 := newFakeWhisper(t, "die")
	_, err = w2.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || !strings.Contains(err.Error(), "Segmentation fault") {
		t.Fatalf("要帶 stderr 的尾巴：%v", err)
	}
	waitForSpeech(t, "程序收尾", func() bool { w2.mu.Lock(); defer w2.mu.Unlock(); return w2.cpuOnly })
	_, _ = w2.Transcribe(context.Background(), "/x/b.weba")
	if len(*launches2) != 2 || !strings.Contains(strings.Join((*launches2)[1], " "), "--cpu-only") || strings.Contains(strings.Join((*launches2)[0], " "), "--cpu-only") {
		t.Fatalf("重啟要加 --cpu-only：%v", *launches2)
	}
	_ = launches
}

func TestWhisperRequestFailureAndTimeout(t *testing.T) {
	w, _ := newFakeWhisper(t, "fail")
	_, err := w.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || err.Error() != "語音辨識失敗：ffmpeg 讀不了錄音檔" {
		t.Fatalf("請求失敗：%v", err)
	}
	s, _ := newFakeWhisper(t, "silent")
	s.firstWait = 300 * time.Millisecond
	s.nextWait = 300 * time.Millisecond
	_, err = s.Transcribe(context.Background(), "/x/a.weba")
	if err == nil || !strings.Contains(err.Error(), "逾時（第一次使用要載入或下載模型") {
		t.Fatalf("第一則逾時：%v", err)
	}
	s.mu.Lock()
	gone := s.worker == nil
	s.mu.Unlock()
	if !gone {
		t.Fatal("逾時後卡住的程序不再用")
	}
	// 取消
	c, _ := newFakeWhisper(t, "silent")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c.Transcribe(ctx, "/x/a.weba"); err == nil || ctx.Err() == nil {
		t.Fatalf("取消要返回：%v", err)
	}
}

func TestWhisperIdleStopAndDispose(t *testing.T) {
	w, launches := newFakeWhisper(t, "ok")
	w.idleAfter = 10 * time.Millisecond
	if _, err := w.Transcribe(context.Background(), "/x/a.weba"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	w.stopIfIdle()
	waitForSpeech(t, "閒置結束", func() bool { w.mu.Lock(); defer w.mu.Unlock(); return w.worker == nil })
	if _, err := w.Transcribe(context.Background(), "/x/b.weba"); err != nil || len(*launches) != 2 {
		t.Fatalf("閒置結束後下一則重新啟動：%v %d", err, len(*launches))
	}
	w.dispose()
	if _, err := w.Transcribe(context.Background(), "/x/c.weba"); err == nil {
		t.Fatal("關閉後不再辨識")
	}
}

// 腳本本身要是合法的 Python（沒有 python3 就略過；不載入 faster-whisper、不錄音）
func TestWhisperScriptCompiles(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("沒有 python3")
	}
	script := filepath.Join(t.TempDir(), "w.py")
	if err := os.WriteFile(script, []byte(voiceWorkerScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(py, "-c", "import sys;compile(open(sys.argv[1],encoding='utf8').read(),'w','exec')", script).CombinedOutput(); err != nil {
		t.Fatalf("腳本語法錯誤：%v %s", err, out)
	}
	if strings.Contains(voiceWorkerScript, "creationflags") {
		t.Fatal("Windows 專用的 creationflags 在 macOS／Linux 會出錯")
	}
}
