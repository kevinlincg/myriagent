package agent

import (
	"bytes"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"testing"
)

func TestBrainImageExport(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, ".gemini", "antigravity-cli", "brain", "8cb295df-d9b3-44d7-8ebb-59b39306588e")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, "screen.png")
	var b bytes.Buffer
	png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 3, 3)))
	os.WriteFile(path, b.Bytes(), 0600)
	dest := filepath.Join(root, "attachments")
	exported, err := exportBrainImage(path, dest)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(exported)
	if !bytes.Equal(got, b.Bytes()) || !mediaInScope([]string{dest}, exported) {
		t.Fatal("圖片匯出內容或範圍錯誤")
	}
	it := &Item{HTML: `<img src="` + mediaURL(path) + `">`}
	if !declaredMediaPath(it, path) || declaredMediaPath(it, filepath.Join(dir, "other.png")) {
		t.Fatal("只允許明確貼出的圖片")
	}
	os.WriteFile(path, []byte("not an image"), 0600)
	if _, err := exportBrainImage(path, dest); err == nil {
		t.Fatal("假圖片不可匯出")
	}
	os.Remove(path)
	secret := filepath.Join(root, "secret.png")
	os.WriteFile(secret, b.Bytes(), 0600)
	os.Symlink(secret, path)
	if _, err := exportBrainImage(path, dest); err == nil {
		t.Fatal("符號連結不可匯出")
	}
	if _, err := exportBrainImage(secret, dest); err == nil {
		t.Fatal("非產出目錄不可匯出")
	}
}

func TestBrainMarkdownExport(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".gemini", "antigravity-cli", "brain", "04537e9a-b992-4ac2-85f8-6404ed2b56d6")
	os.MkdirAll(dir, 0700)
	path := filepath.Join(dir, "REPORT.md")
	os.WriteFile(path, []byte("# 驗收報告\n完成"), 0600)
	out, err := exportBrainImage(path, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(out)
	if string(got) != "# 驗收報告\n完成" {
		t.Fatal("內容不符")
	}
	os.WriteFile(path, []byte("-----BEGIN PRIVATE KEY-----\nsecret"), 0600)
	if _, err := exportBrainImage(path, t.TempDir()); err == nil {
		t.Fatal("憑證不可匯出")
	}
}
