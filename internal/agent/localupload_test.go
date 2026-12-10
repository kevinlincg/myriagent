package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

type localUploadTestFile struct {
	name string
	data []byte
}

func localUploadTestBody(t *testing.T, id string, count int, files ...localUploadTestFile) ([]byte, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	cmd, _ := json.Marshal(localUploadCommand{Cmd: "addFiles", ConversationID: id, FileCount: count})
	if err := mw.WriteField("command", string(cmd)); err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		p, err := mw.CreateFormFile("files", f.name)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = p.Write(f.data)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return body.Bytes(), mw.FormDataContentType()
}
func localUploadTestRequest(t *testing.T, s *server, token, id string, count int, files ...localUploadTestFile) (*http.Request, *httptest.ResponseRecorder) {
	body, contentType := localUploadTestBody(t, id, count, files...)
	r := httptest.NewRequest("POST", "http://127.0.0.1:43210/local-upload", bytes.NewReader(body))
	r.Header.Set("Content-Type", contentType)
	r.Header.Set("Origin", "http://127.0.0.1:43210")
	r.Header.Set("X-Myriagent-Upload", token)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	return r, httptest.NewRecorder()
}
func localUploadTestSetup(t *testing.T) (*Hub, *testView, *server, string, string) {
	t.Helper()
	h, tv := newTestHub(t)
	id := tv.newDraft()
	s, err := newServer(h, "test-local-cookie")
	if err != nil {
		t.Fatal(err)
	}
	token, forget := s.registerLocalUpload(tv.v)
	t.Cleanup(forget)
	return h, tv, s, token, id
}
func TestLocalUploadFilesBecomeAttachments(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	h, tv, s, token, id := localUploadTestSetup(t)
	var picture bytes.Buffer
	_ = png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	r, w := localUploadTestRequest(t, s, token, id, 2, localUploadTestFile{"截圖.png", picture.Bytes()}, localUploadTestFile{"../../notes.txt", []byte("hello")})
	s.ServeHTTP(w, r)
	if w.Code != http.StatusAccepted {
		t.Fatalf("上傳 %d %s", w.Code, w.Body.String())
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.mu.Lock()
		c := h.convs[id]
		done := len(c.attState().pending) == 2 && c.att.importing == 0
		if done {
			names := map[string]bool{}
			for _, a := range c.att.pending {
				names[a.FileName] = true
				if !strings.HasPrefix(a.StoredPath, h.attachmentDir(id)+string(os.PathSeparator)) {
					t.Fatal("附件越界", a.StoredPath)
				}
			}
			if !names["截圖.png"] || !names["notes.txt"] {
				t.Fatal(names)
			}
		}
		h.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("附件未完成匯入")
		}
		time.Sleep(10 * time.Millisecond)
	}
	wire := tv.waitAttachments(id, 2)
	kinds := map[string]bool{}
	for _, raw := range wire {
		a := raw.(map[string]any)
		kinds[a["kind"].(string)] = true
		if a["kind"] == "Image" && a["thumbUrl"] == nil {
			t.Fatal("圖片未帶縮圖", a)
		}
	}
	if !kinds["Image"] || !kinds["Document"] {
		t.Fatal("輸入區沒有圖片與普通檔案", wire)
	}
	paths, _ := filepath.Glob(filepath.Join(os.TempDir(), "myriagent-local-upload-*"))
	if len(paths) != 0 {
		t.Fatal("上傳暫存未清除", paths)
	}
}
func TestLocalUploadRejectsWrongOriginSessionAndView(t *testing.T) {
	h, tv, s, token, id := localUploadTestSetup(t)
	cases := []struct {
		name   string
		mutate func(*http.Request)
		status int
	}{
		{"沒有cookie", func(r *http.Request) { r.Header.Del("Cookie") }, 401},
		{"跨站", func(r *http.Request) { r.Header.Set("Origin", "https://evil.example") }, 403},
		{"缺少Origin", func(r *http.Request) { r.Header.Del("Origin") }, 403},
		{"沒有檢視權杖", func(r *http.Request) { r.Header.Del("X-Myriagent-Upload") }, 403},
		{"錯檢視權杖", func(r *http.Request) { r.Header.Set("X-Myriagent-Upload", "wrong") }, 403},
		{"宣告超過上限", func(r *http.Request) { r.ContentLength = localUploadMaxBody + 1 }, 413},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, w := localUploadTestRequest(t, s, token, id, 1, localUploadTestFile{"x.txt", []byte("x")})
			tc.mutate(r)
			s.ServeHTTP(w, r)
			if w.Code != tc.status {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
		})
	}
	h.mu.Lock()
	delete(tv.v.open, id)
	h.mu.Unlock()
	r, w := localUploadTestRequest(t, s, token, id, 1, localUploadTestFile{"x.txt", []byte("x")})
	s.ServeHTTP(w, r)
	if w.Code != 409 {
		t.Fatal(w.Code)
	}
}
func TestLocalUploadFailureReleasesSlotsAndTemp(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	h, _, s, token, id := localUploadTestSetup(t)
	r, w := localUploadTestRequest(t, s, token, id, 2, localUploadTestFile{"x.txt", []byte("x")})
	s.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatal(w.Code, w.Body.String())
	}
	h.mu.Lock()
	st := h.convs[id].attState()
	count := st.importing + len(st.pending)
	h.mu.Unlock()
	if count != 0 {
		t.Fatal("失敗仍佔名額", count)
	}
	paths, _ := filepath.Glob(filepath.Join(os.TempDir(), "myriagent-local-upload-*"))
	if len(paths) != 0 {
		t.Fatal("失敗未清除暫存", paths)
	}
	// 實際串流超限也要釋放名額，不能只信 Content-Length。
	r, w = localUploadTestRequest(t, s, token, id, 1, localUploadTestFile{"x.txt", bytes.Repeat([]byte("x"), 2048)})
	r.Body = http.MaxBytesReader(w, r.Body, 1000)
	r.ContentLength = -1
	s.ServeHTTP(w, r)
	if w.Code != 413 {
		t.Fatal(w.Code, w.Body.String())
	}
	h.mu.Lock()
	count = h.convs[id].attState().importing
	h.mu.Unlock()
	if count != 0 {
		t.Fatal(count)
	}
	paths, _ = filepath.Glob(filepath.Join(os.TempDir(), "myriagent-local-upload-*"))
	if len(paths) != 0 {
		t.Fatal(paths)
	}
}
func TestLocalUploadReservesAttachmentSlotsWhileReceiving(t *testing.T) {
	h, _, s, token, id := localUploadTestSetup(t)
	body, ct := localUploadTestBody(t, id, 1, localUploadTestFile{"x.txt", []byte("slow data")})
	// 送到檔案開始之前就停住，檢查上傳中的名額。
	stop := bytes.Index(body, []byte("slow data"))
	pr, pw := io.Pipe()
	r := httptest.NewRequest("POST", "http://127.0.0.1:43210/local-upload", pr)
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Origin", "http://127.0.0.1:43210")
	r.Header.Set("X-Myriagent-Upload", token)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	done := make(chan struct{})
	go func() { s.ServeHTTP(httptest.NewRecorder(), r); close(done) }()
	go func() { _, _ = pw.Write(body[:stop]) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		busy := h.convs[id].attState().importing == 1
		h.mu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("上傳尚未預留名額")
		}
		time.Sleep(time.Millisecond)
	}
	second, w := localUploadTestRequest(t, s, token, id, 20)
	s.ServeHTTP(w, second)
	if w.Code != 409 {
		t.Fatal("並行上傳超過名額仍接受", w.Code)
	}
	_ = pw.CloseWithError(io.ErrUnexpectedEOF)
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("中斷後未停止")
	}
	h.mu.Lock()
	count := h.convs[id].attState().importing
	h.mu.Unlock()
	if count != 0 {
		t.Fatal("中斷後名額沒釋放", count)
	}
}
func TestLocalUploadWebSocketCapability(t *testing.T) {
	h, tv, s, _, id := localUploadTestSetup(t)
	_ = h
	_ = tv
	_ = id
	host := httptest.NewServer(s)
	defer host.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(host.URL, "http")+"/ws", &websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {cookieName + "=" + s.token}, "Origin": {host.URL}}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	_, raw, err := c.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var init map[string]any
	_ = json.Unmarshal(raw, &init)
	token, _ := init["uploadToken"].(string)
	if init["type"] != "localBridge" || len(token) != 64 {
		t.Fatal("橋接沒有收到上傳能力", init)
	}
}

func TestLocalUploadClosedViewDuringBody(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	h, tv, s, token, id := localUploadTestSetup(t)
	body, ct := localUploadTestBody(t, id, 1, localUploadTestFile{"x.txt", []byte("slow data")})
	stop := bytes.Index(body, []byte("slow data"))
	pr, pw := io.Pipe()
	r := httptest.NewRequest("POST", "http://127.0.0.1:43210/local-upload", pr)
	r.Header.Set("Content-Type", ct)
	r.Header.Set("Origin", "http://127.0.0.1:43210")
	r.Header.Set("X-Myriagent-Upload", token)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: s.token})
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { s.ServeHTTP(w, r); close(done) }()
	go func() { _, _ = pw.Write(body[:stop]) }()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.mu.Lock()
		busy := h.convs[id].attState().importing == 1
		h.mu.Unlock()
		if busy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("未開始接收")
		}
		time.Sleep(time.Millisecond)
	}
	h.removeView(tv.v)
	go func() { _, _ = pw.Write(body[stop:]); _ = pw.Close() }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("關閉檢視後未結束")
	}
	if w.Code != 409 {
		t.Fatal("關閉的檢視仍能附加", w.Code, w.Body.String())
	}
	paths, _ := filepath.Glob(filepath.Join(os.TempDir(), "myriagent-local-upload-*"))
	if len(paths) != 0 {
		t.Fatal("關閉後暫存未清除", paths)
	}
}
