package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func (e *mediaE2E) publishMedia(t *testing.T, data []byte, name string) (string, string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.s.mu.Lock()
		synced := e.s.lastSync > 0
		e.s.mu.Unlock()
		if synced {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("初次同步沒有完成")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.h.mu.Lock()
	c := e.h.convs[e.id]
	dir := e.h.attachmentDir(e.id)
	_ = os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
	it := c.addItem("User")
	it.Status = "Done"
	it.HTML = `<img src="` + mediaURL(path) + `">`
	it.Attachments = []Attachment{{ID: "att-media", Name: name, Kind: "image", Path: path}}
	wire := syncWireItemFor(e.s, c, it)
	e.h.mu.Unlock()
	var m map[string]any
	_ = json.Unmarshal(wire, &m)
	refs := m["mediaRefs"].([]any)
	ref := refs[0].(string)
	e.s.mu.Lock()
	conn := e.s.conn
	e.s.mu.Unlock()
	if err := e.s.fullConv(context.Background(), conn, e.id, ""); err != nil {
		t.Fatal(err)
	}
	return syncproto.MediaKey(e.dev, ref), path
}
func (e *mediaE2E) getMedia(t *testing.T, path, rangeHeader string) (int, []byte, http.Header) {
	t.Helper()
	r, _ := http.NewRequest("GET", e.o.origin+path, nil)
	if rangeHeader != "" {
		r.Header.Set("Range", rangeHeader)
	}
	resp, err := e.o.client.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, b, resp.Header
}
func TestMediaRelayRangeAndPolicyE2E(t *testing.T) {
	e := newMediaE2E(t)
	data := bytes.Repeat([]byte("0123456789"), 100)
	key, _ := e.publishMedia(t, data, "中文 圖片.png")
	for _, tc := range []struct {
		rangeHeader string
		status      int
		want        []byte
	}{{"", 200, data}, {"bytes=11-29", 206, data[11:30]}, {"bytes=-17", 206, data[len(data)-17:]}, {"bytes=999999-", 416, nil}} {
		st, b, h := e.getMedia(t, "/m/"+key, tc.rangeHeader)
		if st != tc.status || tc.want != nil && !bytes.Equal(b, tc.want) {
			t.Fatalf("Range %q status=%d body=%q", tc.rangeHeader, st, b)
		}
		if h.Get("Content-Security-Policy") != syncproto.MediaCsp || h.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatal("缺安全標頭")
		}
		if st == 200 && !strings.Contains(h.Get("Content-Disposition"), "%E4%B8%AD") {
			t.Fatalf("中文檔名 %v", h)
		}
	}
	e.tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "Off"})
	e.s.mu.Lock()
	e.s.cfg.Local.RemoteControlLevel = "Off"
	e.s.mu.Unlock()
	if st, _, _ := e.getMedia(t, "/m/"+key, ""); st != 403 {
		t.Fatalf("Off 應拒絕原檔，得到 %d", st)
	}
}
func TestMediaRelaySegmentsAndThumbnailE2E(t *testing.T) {
	e := newMediaE2E(t)
	large := bytes.Repeat([]byte("a"), syncproto.MaxSegmentBytes+31)
	key, _ := e.publishMedia(t, large, "large.png")
	if st, b, _ := e.getMedia(t, "/m/"+key, ""); st != 200 || !bytes.Equal(b, large) {
		t.Fatalf("多段 %d %d", st, len(b))
	}
	if st, b, h := e.getMedia(t, "/m/"+key, "bytes=0-"); st != 206 || len(b) != syncproto.MaxSegmentBytes || h.Get("Content-Range") != syncproto.ContentRange(0, syncproto.MaxSegmentBytes-1, int64(len(large))) {
		t.Fatalf("夾在 8MB：%d %d %v", st, len(b), h)
	}
	img := image.NewRGBA(image.Rect(0, 0, 32, 20))
	img.Set(0, 0, color.RGBA{255, 0, 0, 255})
	var out bytes.Buffer
	_ = png.Encode(&out, img)
	key, _ = e.publishMedia(t, out.Bytes(), "小圖.png")
	e.s.mu.Lock()
	e.s.cfg.Local.RemoteControlLevel = "Off"
	e.s.mu.Unlock()
	if st, b, h := e.getMedia(t, "/t/"+key+"?s=160", ""); st != 200 || !bytes.HasPrefix(b, []byte("\x89PNG")) || h.Get("ETag") == "" {
		t.Fatalf("Off 仍應給縮圖：%d %q", st, b)
	}
	// 快取供原檔政策 Off 時退回縮圖。
	if st, _, h := e.getMedia(t, "/m/"+key, ""); st != 200 || h.Get(syncproto.HdrFallback) != "thumb" {
		t.Fatalf("縮圖退回 %d %v", st, h)
	}
	e.s.stopConnection()
	time.Sleep(50 * time.Millisecond)
	if st, _, _ := e.getMedia(t, "/t/"+key+"?s=320", ""); st != 200 {
		t.Fatalf("離線仍取快取：%d", st)
	}
}
func TestMediaScopedOpenRejectsEscape(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.png")
	_ = os.WriteFile(outside, []byte("secret"), 0600)
	_ = os.Symlink(outside, filepath.Join(root, "image.png"))
	if f, err := openScopedMedia([]string{root}, filepath.Join(root, "image.png")); err == nil {
		f.Close()
		t.Fatal("連結不能越出根")
	}
	_ = os.WriteFile(filepath.Join(root, "auth.json"), []byte("secret"), 0600)
	if f, err := openScopedMedia([]string{root}, filepath.Join(root, "auth.json")); err == nil {
		f.Close()
		t.Fatal("憑證檔名不能讀")
	}
}

func TestMediaFileFetchAndListE2E(t *testing.T) {
	e := newMediaE2E(t)
	e.h.mu.Lock()
	root := e.h.convs[e.id].workDir(e.h)
	e.h.mu.Unlock()
	_ = os.MkdirAll(root, 0700)
	report := filepath.Join(root, "報告.txt")
	body := []byte("這是公開報告")
	_ = os.WriteFile(report, body, 0600)
	_, cid := e.b.cmd(map[string]any{"cmd": "fileFetch", "conversationId": e.sid, "requestId": "fetch-report", "path": report})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("fileFetch %v", r)
	}
	msg := e.b.wait("檔案參照", func(m map[string]any) bool { return m["type"] == "fileRef" && m["requestId"] == "fetch-report" })
	url, ok := msg["url"].(string)
	if !ok {
		t.Fatalf("參照 %v", msg)
	}
	if st, b, h := e.getMedia(t, url, ""); st != 200 || !bytes.Equal(b, body) || h.Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("文字下載 %d %q %v", st, b, h)
	}
	_ = os.WriteFile(report, []byte("api_key = sk-proj-abcdefghijklmnopqrstuvxyz"), 0600)
	if st, _, _ := e.getMedia(t, url, ""); st != 403 {
		t.Fatalf("發參照之後變成權杖也必須拒絕：%d", st)
	}
	_, cid = e.b.cmd(map[string]any{"cmd": "listFiles", "conversationId": e.sid, "requestId": "list-report", "path": root})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("listFiles %v", r)
	}
	e.b.wait("檔案清單", func(m map[string]any) bool { return m["type"] == "files" && m["requestId"] == "list-report" })
}
func TestMediaThumbnailPushE2E(t *testing.T) {
	e := newMediaE2E(t)
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	var out bytes.Buffer
	_ = png.Encode(&out, img)
	key, _ := e.publishMedia(t, out.Bytes(), "push.png")
	e.s.mu.Lock()
	conn := e.s.conn
	e.s.mu.Unlock()
	e.s.pushMissingThumbs(context.Background(), conn)
	e.s.stopConnection()
	time.Sleep(100 * time.Millisecond)
	if st, b, _ := e.getMedia(t, "/t/"+key+"?s=320", ""); st != 200 || !bytes.HasPrefix(b, []byte("\x89PNG")) {
		t.Fatalf("離線後仍有推送縮圖 %d %q", st, b)
	}
}
func TestMediaCredentialScan(t *testing.T) {
	for _, text := range []string{"Authorization: Bearer abcdefghijklmnop", "refresh_token = xyz", "-----BEGIN RSA PRIVATE KEY-----", "password: secret"} {
		if !mediaHasCredential(text, 0) {
			t.Fatalf("漏掉 %q", text)
		}
	}
	root := t.TempDir()
	p := filepath.Join(root, "public.txt")
	public := []byte("這是公開報告\n")
	if err := os.WriteFile(p, public, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(p)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if data, text, err := readRemoteFile(f, int64(len(public))); err != nil || !text || !bytes.Equal(data, public) {
		t.Fatalf("公開文字 %v %v", text, err)
	}
	// 宣告大小大於實際內容時，視為讀取中被截短，不能把不完整內容當成功。
	if _, _, err := readRemoteFile(f, int64(len(public))+1); err != io.ErrUnexpectedEOF {
		t.Fatalf("截短檔案應拒絕：%v", err)
	}
}

func TestMediaRefFreshAndDisconnectedReply(t *testing.T) {
	e := newMediaE2E(t)
	e.h.mu.Lock()
	c := e.h.convs[e.id]
	a := e.h.issueMediaRef(c, "@file", filepath.Join(c.workDir(e.h), "a.txt"), "")
	b := e.h.issueMediaRef(c, "@file", filepath.Join(c.workDir(e.h), "a.txt"), "")
	e.h.mu.Unlock()
	if a == b {
		t.Fatal("每次fileFetch要有完整新有效期")
	}
	key, _ := e.publishMedia(t, []byte("image"), "disconnect.png")
	_, ref, _ := syncproto.ParseMediaKey(key)
	e.s.mu.Lock()
	conn := e.s.conn
	e.s.mu.Unlock()
	e.s.stopConnection()
	e.s.mu.Lock()
	e.s.cfg = nil
	e.s.conn = nil
	e.s.mu.Unlock()
	e.s.answerMedia(conn, syncproto.MediaRequest{RelayID: syncproto.NewMediaRef(), Ref: ref, Purpose: "media"})
}
func TestMediaScopedDirectoryAndBlockedRoots(t *testing.T) {
	root := t.TempDir()
	blocked := filepath.Join(root, "custom-agent-config")
	_ = os.MkdirAll(blocked, 0700)
	_ = os.WriteFile(filepath.Join(blocked, "data.txt"), []byte("synthetic"), 0600)
	_ = os.Symlink(blocked, filepath.Join(root, "alias"))
	if f, err := openScopedPath([]string{root}, filepath.Join(root, "alias"), true, blocked); err == nil {
		f.Close()
		t.Fatal("列目錄不能追連結")
	}
	if f, err := openScopedMedia([]string{root}, filepath.Join(blocked, "data.txt"), blocked); err == nil {
		f.Close()
		t.Fatal("自訂設定根不能下載")
	}
	if f, err := openScopedPath([]string{root}, root, true, blocked); err != nil {
		t.Fatalf("工作根仍可列 %v", err)
	} else {
		f.Close()
	}
}

func TestMediaExternalURLPreservedAndListVersion(t *testing.T) {
	h := &Hub{root: t.TempDir()}
	c := &Conv{Meta: ConvMeta{ID: "test"}}
	s := &syncer{h: h, cfg: &syncConfig{DeviceID: "d_00000000000000000000000000"}}
	original := `<img src="https://example.test/media?id=123"><img src="https://example.test/thumb?path=%2Fexternal.png">`
	wire := syncWireItemFor(s, c, &Item{ID: "item", HTML: original})
	var m map[string]any
	_ = json.Unmarshal(wire, &m)
	if m["html"] != original {
		t.Fatalf("外站URL不應被改寫：%v", m["html"])
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	a := h.issueMediaRef(c, "@list", "/synthetic/image.png", "", "version1")
	b := h.issueMediaRef(c, "@list", "/synthetic/image.png", "", "version2")
	if a == b {
		t.Fatal("抽屜圖片版本變更必須換參照")
	}
}
func TestMediaUploadDuplicateAcrossConversationsRejected(t *testing.T) {
	e := newMediaE2E(t)
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	v, _ := remoteHubUploads.LoadOrStore(e.h, map[string]bool{})
	active := v.(map[string]bool)
	active["shared-upload"] = true
	defer delete(active, "shared-upload")
	c := e.h.convs[e.id]
	code, _ := e.h.startRemoteUploads(e.s, c, []syncproto.UploadClaim{{UploadID: "shared-upload", Name: "a.txt", Size: 1, Sha256: strings.Repeat("0", 64)}}, nil, nil)
	if code != syncproto.CodeBusy || c.attState().importing != 0 {
		t.Fatalf("同中樞的重複上傳應先拒絕：%s", code)
	}
}

func TestMediaRemoteSendKeepsLocalAttachments(t *testing.T) {
	h, tv := newTestHub(t)
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "hello"})
	tv.wait("初次回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：hello") })
	h.mu.Lock()
	c := h.convs[id]
	st := c.attState()
	st.pending = []*attachment{{ID: "local", FileName: "local.txt"}, {ID: "web", FileName: "web.txt"}}
	st.uploadAttachments["upload1"] = "web"
	h.send(remoteDiscardView(), c, "遠端訊息")
	left := len(st.pending)
	leftID := ""
	if left > 0 {
		leftID = st.pending[0].ID
	}
	h.mu.Unlock()
	if left != 1 || leftID != "local" {
		t.Fatal("遠端送出不能取走本機待送附件")
	}
	h.mu.Lock()
	c.running = true
	h.finishVoiceMessage(c, &attachment{ID: "voice", FileName: "voice.weba"}, "語音逐字稿", 2, true)
	pending := c.attState().pending
	last := c.queue[len(c.queue)-1]
	h.mu.Unlock()
	if len(pending) != 1 || pending[0].ID != "local" || len(last.atts) != 1 || last.atts[0].ID != "voice" {
		t.Fatal("遠端語音不能取走本機待送附件")
	}
}

func TestMediaFileChangedDuringRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "report.txt")
	_ = os.WriteFile(path, []byte("short"), 0600)
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, _, err := readRemoteFile(f, 50); err == nil {
		t.Fatal("檔案在stat後被縮短不能以舊長度切片")
	}
}
