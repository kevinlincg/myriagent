package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/kevinlincg/myriagent/internal/syncproto"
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
	it.HTML = `<img src="` + mediaURL(path) + `">`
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
