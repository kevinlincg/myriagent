package agent

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"html"
	"image"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// 只匯出項目中明確貼出的 Antigravity 產出；不開放帳戶設定目錄。
func declaredMediaPath(it *Item, path string) bool {
	for _, text := range []string{it.HTML, it.DetailHTML} {
		for _, m := range declaredOutputURL.FindAllStringSubmatch(text, -1) {
			u, err := url.Parse(html.UnescapeString(m[1]))
			if err == nil && u.Query().Get("path") == path {
				return true
			}
		}
	}
	return false
}

var brainImagePath = regexp.MustCompile(`^(.*/\.gemini/antigravity-cli/brain/[0-9a-fA-F-]{36})/(.+\.(?:png|jpg|jpeg|webp|gif|md))$`)

// 先在受限來源開檔，再檢查圖像格式、大小並複製到對話附件。
// 不持有 h.mu；來源或檔案被換成符號連結時拒絕，不讀設定檔。
func exportBrainImage(path, dest string) (string, error) {
	m := brainImagePath.FindStringSubmatch(filepath.ToSlash(path))
	if m == nil || forbiddenMediaName(path) {
		return "", os.ErrPermission
	}
	prefix := strings.Index(filepath.ToSlash(path), "/.gemini/")
	base, err := filepath.EvalSymlinks(filepath.FromSlash(filepath.ToSlash(path)[:prefix]))
	if err != nil {
		return "", os.ErrPermission
	}
	expectedRoot := filepath.Join(base, filepath.FromSlash(m[1][prefix+1:]))
	sourceRoot, err := filepath.EvalSymlinks(filepath.FromSlash(m[1]))
	if err != nil || sourceRoot != expectedRoot {
		return "", os.ErrPermission
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != filepath.Join(sourceRoot, m[2]) {
		return "", os.ErrPermission
	}
	f, err := openScopedMedia([]string{filepath.FromSlash(m[1])}, path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || fi.Size() > 32<<20 {
		return "", os.ErrPermission
	}
	data, err := io.ReadAll(io.LimitReader(f, (32<<20)+1))
	if err != nil || len(data) > 32<<20 {
		return "", os.ErrPermission
	}
	if strings.EqualFold(filepath.Ext(path), ".md") {
		checked, text, checkErr := readRemoteFile(f, fi.Size())
		if checkErr != nil || !text {
			return "", os.ErrPermission
		}
		data = checked
	} else {
		cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
		if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || int64(cfg.Width)*int64(cfg.Height) > 40_000_000 {
			return "", os.ErrPermission
		}
	}

	target := filepath.Join(dest, fmt.Sprintf("hub-%x%s", sha256.Sum256(data), filepath.Ext(path)))
	if err := os.MkdirAll(dest, 0700); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dest, ".hub-export-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if err := os.Rename(tmp.Name(), target); err != nil {
		return "", err
	}
	return target, nil
}
