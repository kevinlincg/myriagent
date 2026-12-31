package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
	"image"
	"image/png"
	"net/url"
	"os"
	"path/filepath"
	"testing"
)

func TestDeclaredOutputExactAndPrivate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "圖.png")
	os.WriteFile(path, []byte("image"), 0600)
	items := []*Item{{HTML: `<img src="` + mediaURL(path) + `">`}}
	if !declaredOutputFile(items, path, nil) {
		t.Fatal("已貼出的圖片應可讀")
	}
	sibling := filepath.Join(dir, "另一張.png")
	os.WriteFile(sibling, []byte("other"), 0600)
	if declaredOutputFile(items, sibling, nil) || declaredOutputFile(items, path, []string{dir}) {
		t.Fatal("不可開放其他檔案或封鎖目錄")
	}
	private := filepath.Join(dir, ".ssh")
	os.Mkdir(private, 0700)
	secret := filepath.Join(private, "photo.png")
	os.WriteFile(secret, []byte("private"), 0600)
	alias := filepath.Join(dir, "alias.png")
	os.Symlink(secret, alias)
	if declaredOutputFile([]*Item{{HTML: `<img src="` + mediaURL(alias) + `">`}}, alias, nil) {
		t.Fatal("不可經符號連結讀私密目錄")
	}
}

func TestDeclaredOutsideMediaAndDownloadE2E(t *testing.T) {
	e := newMediaE2E(t)
	path := filepath.Join(t.TempDir(), "外部圖片.png")
	data := []byte("outside-image")
	os.WriteFile(path, data, 0600)
	e.h.mu.Lock()
	c := e.h.convs[e.id]
	it := c.addItem("Assistant")
	it.HTML = `<img src="` + mediaURL(path) + `"><a href="/open?path=` + url.QueryEscape(path) + `">截圖</a>`
	wire := syncWireItemFor(e.s, c, it)
	e.h.mu.Unlock()
	var m map[string]any
	json.Unmarshal(wire, &m)
	ref := m["mediaRefs"].([]any)[0].(string)
	e.s.mu.Lock()
	conn := e.s.conn
	e.s.mu.Unlock()
	if err := e.s.fullConv(context.Background(), conn, e.id, ""); err != nil {
		t.Fatal(err)
	}
	if status, b, _ := e.getMedia(t, "/m/"+syncproto.MediaKey(e.dev, ref), ""); status != 200 || !bytes.Equal(b, data) {
		t.Fatalf("圖片轉送：%d %s", status, b)
	}
	_, cid := e.b.cmd(map[string]any{"cmd": "fileFetch", "conversationId": e.sid, "requestId": "outside", "path": path})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatal(r)
	}
	msg := e.b.wait("外部圖片下載", func(m map[string]any) bool { return m["type"] == "fileRef" && m["requestId"] == "outside" })
	u, ok := msg["url"].(string)
	if !ok {
		t.Fatal(msg)
	}
	if status, b, _ := e.getMedia(t, u, ""); status != 200 || !bytes.Equal(b, data) {
		t.Fatalf("下載：%d", status)
	}
}

func TestBrainImageRelayE2E(t *testing.T) {
	e := newMediaE2E(t)
	root := t.TempDir()
	dir := filepath.Join(root, ".gemini", "antigravity-cli", "brain", "8cb295df-d9b3-44d7-8ebb-59b39306588e")
	os.MkdirAll(dir, 0700)
	dir = filepath.Join(dir, "scratch", "shots")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, "screen.png")
	var data bytes.Buffer
	png.Encode(&data, image.NewRGBA(image.Rect(0, 0, 3, 3)))
	os.WriteFile(path, data.Bytes(), 0600)
	e.h.mu.Lock()
	e.h.accounts = append(e.h.accounts, &Account{ID: "export-private", ConfigDir: filepath.Join(root, ".gemini"), ExistingFolder: true, Provider: "Gemini"})
	c := e.h.convs[e.id]
	it := c.addItem("Assistant")
	it.HTML = `<img src="` + mediaURL(path) + `"><a href="/open?path=` + url.QueryEscape(path) + `">截圖</a>`
	wire := syncWireItemFor(e.s, c, it)
	e.h.mu.Unlock()
	var m map[string]any
	json.Unmarshal(wire, &m)
	ref := m["mediaRefs"].([]any)[0].(string)
	e.s.mu.Lock()
	conn := e.s.conn
	e.s.mu.Unlock()
	if err := e.s.fullConv(context.Background(), conn, e.id, ""); err != nil {
		t.Fatal(err)
	}
	if status, b, _ := e.getMedia(t, "/m/"+syncproto.MediaKey(e.dev, ref), ""); status != 200 || !bytes.Equal(b, data.Bytes()) {
		t.Fatalf("產出圖片轉送：%d %s", status, b)
	}
	if status, _, _ := e.getMedia(t, "/t/"+syncproto.MediaKey(e.dev, ref), ""); status != 200 {
		t.Fatalf("產出縮圖轉送：%d", status)
	}
	_, cid := e.b.cmd(map[string]any{"cmd": "fileFetch", "conversationId": e.sid, "requestId": "brain-link", "path": path})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatal(r)
	}
	msg := e.b.wait("圖片連結", func(m map[string]any) bool { return m["type"] == "fileRef" && m["requestId"] == "brain-link" })
	u, ok := msg["url"].(string)
	if !ok {
		t.Fatal(msg)
	}
	if status, b, _ := e.getMedia(t, u, ""); status != 200 || !bytes.Equal(b, data.Bytes()) {
		t.Fatalf("連結原圖：%d", status)
	}

}

func TestBrainNestedLinkExport(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".gemini", "antigravity-cli", "brain", "04537e9a-b992-4ac2-85f8-6404ed2b56d6", "scratch", "shots")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, "screen.png")
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 3, 3)))
	os.WriteFile(path, b.Bytes(), 0600)
	it := &Item{HTML: `<a href="/open?path=` + url.QueryEscape(path) + `">截圖</a>`}
	if !declaredMediaPath(it, path) {
		t.Fatal("文字連結未辨識")
	}
	if _, err := exportBrainImage(path, t.TempDir()); err != nil {
		t.Fatal(err)
	}
}
