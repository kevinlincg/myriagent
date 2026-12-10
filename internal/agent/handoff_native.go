package agent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// 關閉 CLI 是非同步的；原生歷史仍有 writer 時直接交給完整交接，不在 h.mu 裡等程序退出。
var nativeClosing sync.Map // *Conv → <-chan struct{}
func rememberNativeClosing(c *Conv, done <-chan struct{}) {
	nativeClosing.Store(c, done)
	go func() { <-done; nativeClosing.CompareAndDelete(c, done) }()
}
func nativeWriterClosing(c *Conv) bool {
	value, ok := nativeClosing.Load(c)
	if !ok {
		return false
	}
	select {
	case <-value.(<-chan struct{}):
		return false
	default:
		return true
	}
}

type nativeResumeRecord struct {
	Provider  string `json:"provider"`
	AccountID string `json:"accountId"`
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
}

func (h *Hub) nativeResumePath(c *Conv) string {
	var r nativeResumeRecord
	b, err := os.ReadFile(filepath.Join(h.convDir(c.Meta.ID), "native-resume.json"))
	if err != nil || json.Unmarshal(b, &r) != nil || r.Provider != c.Meta.Provider || r.AccountID != c.Meta.AccountID || r.SessionID != c.Meta.SessionID {
		return ""
	}
	root := filepath.Join(h.convDir(c.Meta.ID), "native-resume")
	allowed := nativePathWithin(root, r.Path)
	if !allowed && c.Meta.Provider == "Codex" {
		if a := h.account(c.Meta.AccountID); a != nil {
			allowed = nativeCodexPathAllowed(a, r.Path)
		}
	}
	if !allowed {
		return ""
	}
	if fi, err := os.Lstat(r.Path); err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return r.Path
}

// true 只表示具備可嘗試續接的歷史；真正接受與否仍由 CLI 回應決定。
// 呼叫時舊程序須已停止、Meta 仍屬於 from。絕不搬移帳戶憑證或整份設定資料夾。
func (h *Hub) prepareClaudeCodexResume(c *Conv, from, to *Account) (bool, error) {
	if c == nil || from == nil || to == nil || from.Provider != to.Provider || c.Meta.Provider != from.Provider || c.Meta.AccountID != from.ID || !c.Meta.SessionStarted || !uuidRe.MatchString(c.Meta.SessionID) || c.Meta.ResumeAt != "" || c.Meta.ForkSourceTranscript != "" {
		return false, nil
	}
	if h.alive(c) || nativeWriterClosing(c) {
		return false, nil
	}
	if from.Provider == "Claude" && (!nativeClaudeProfileMatches(from) || !nativeClaudeProfileMatches(to)) {
		return false, nil
	}
	switch from.Provider {
	case "Claude":
		source := h.transcriptFor(c)
		if source == "" {
			return false, nil
		}
		data, err := nativeReadTranscript(source, c.Meta.SessionID, false)
		if err != nil {
			return false, err
		}
		if nativeSameDirectory(from.resolveConfigDir(), to.resolveConfigDir()) {
			return true, nil
		}
		workDir := c.workDir(h)
		if real, e := filepath.EvalSymlinks(workDir); e == nil {
			workDir = real
		}
		destination := claudeTranscriptPath(to.resolveConfigDir(), c.Meta.SessionID, workDir)
		// 主逐字稿最後才公布；子代理與工具結果只搬該 session 的精確資料夾。
		payload := map[string][]byte{}
		totalBytes := len(data)
		sourceDir := strings.TrimSuffix(source, ".jsonl")
		destinationDir := strings.TrimSuffix(destination, ".jsonl")
		if fi, statErr := os.Lstat(sourceDir); statErr == nil {
			if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
				return false, errors.New("原生 session 附屬資料不是一般資料夾")
			}
			err = filepath.WalkDir(sourceDir, func(path string, entry fs.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if entry.IsDir() {
					return nil
				}
				info, e := entry.Info()
				if e != nil {
					return e
				}
				if !info.Mode().IsRegular() {
					return errors.New("原生 session 附屬資料含非一般檔案")
				}
				b, e := nativeReadStable(path)
				if e != nil {
					return e
				}
				rel, e := filepath.Rel(sourceDir, path)
				if e != nil {
					return e
				}
				totalBytes += len(b)
				if totalBytes > 128<<20 {
					return errors.New("原生歷史與附屬檔過大，改用完整交接檔")
				}
				payload[filepath.Join(destinationDir, rel)] = b
				return nil
			})
			if err != nil {
				return false, err
			}
		} else if !os.IsNotExist(statErr) {
			return false, statErr
		}
		for path, b := range payload {
			if err := nativeCheckDestination(to.resolveConfigDir(), path, b); err != nil {
				return false, err
			}
		}
		if err := nativeCheckDestination(to.resolveConfigDir(), destination, data); err != nil {
			return false, err
		}
		for path, b := range payload {
			if err := nativeWriteExclusive(to.resolveConfigDir(), path, b); err != nil {
				return false, err
			}
		}
		if err := nativeWriteExclusive(to.resolveConfigDir(), destination, data); err != nil {
			return false, err
		}
		return true, nil
	case "Codex":
		source := h.nativeResumePath(c)
		if source == "" {
			source = nativeFindCodexRollout(from.resolveConfigDir(), c.Meta.SessionID)
		}
		if source == "" {
			return false, nil
		}
		data, err := nativeReadTranscript(source, c.Meta.SessionID, true)
		if err != nil {
			return false, err
		}
		if nativeSameDirectory(from.resolveConfigDir(), to.resolveConfigDir()) && h.nativeResumePath(c) == "" {
			return true, nil
		}
		// Codex 官方 ThreadResumeParams.path 支援由精確 rollout 接續；不搬 state DB 或 auth.json。
		// https://github.com/openai/codex/blob/main/codex-rs/app-server-protocol/schema/typescript/v2/ThreadResumeParams.ts
		root := filepath.Join(h.convDir(c.Meta.ID), "native-resume")
		if err := os.MkdirAll(root, 0700); err != nil {
			return false, err
		}
		f, err := os.CreateTemp(root, c.Meta.SessionID+"-*.jsonl")
		if err != nil {
			return false, err
		}
		path := f.Name()
		success := false
		defer func() {
			if !success {
				_ = os.Remove(path)
			}
		}()
		if err = f.Chmod(0600); err == nil {
			_, err = f.Write(data)
		}
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		if err != nil {
			return false, err
		}
		r := nativeResumeRecord{Provider: "Codex", AccountID: to.ID, SessionID: c.Meta.SessionID, Path: path}
		if err := nativeWriteRecord(filepath.Join(h.convDir(c.Meta.ID), "native-resume.json"), r); err != nil {
			return false, err
		}
		success = true
		nativePruneSnapshots(root, path, source)
		return true, nil
	}
	return false, nil
}
func nativeReadStable(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return nil, errors.New("原生歷史不是一般檔案")
	}
	if before.Size() > 128<<20 {
		return nil, errors.New("原生歷史超過安全載入大小，改用完整交接檔")
	}
	b := make([]byte, before.Size())
	if _, err = f.ReadAt(b, 0); err != nil {
		return nil, err
	}
	after, err := f.Stat()
	if err != nil || before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return nil, errors.New("原生歷史仍在變動")
	}
	return b, nil
}
func nativeReadTranscript(path, sid string, codex bool) ([]byte, error) {
	b, err := nativeReadStable(path)
	if err != nil {
		return nil, err
	}
	if len(b) == 0 || b[len(b)-1] != '\n' {
		return nil, errors.New("原生歷史尚未完整寫入")
	}
	found := false
	scan := bufio.NewScanner(bytes.NewReader(b))
	scan.Buffer(make([]byte, 4096), 128<<20)
	for scan.Scan() {
		if len(bytes.TrimSpace(scan.Bytes())) == 0 {
			continue
		}
		var row map[string]any
		if json.Unmarshal(scan.Bytes(), &row) != nil {
			return nil, errors.New("原生歷史格式不完整")
		}
		if codex && str(row, "type") == "session_meta" {
			payload, _ := row["payload"].(map[string]any)
			if str(payload, "id") != sid {
				return nil, errors.New("原生歷史的 session ID 不相符")
			}
			found = true
		}
		if !codex && str(row, "sessionId") == sid {
			found = true
		}
	}
	if err := scan.Err(); err != nil {
		return nil, err
	}
	if !found {
		return nil, errors.New("無法驗證原生歷史的 session ID")
	}
	return b, nil
}
func nativeFindCodexRollout(home, sid string) string {
	found := ""
	for _, folder := range []string{"sessions", "archived_sessions"} {
		_ = filepath.WalkDir(filepath.Join(home, folder), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if entry.Type()&os.ModeSymlink != 0 {
				if entry.IsDir() {
					return filepath.SkipDir
				}
				return nil
			}
			if !entry.IsDir() && (entry.Name() == sid+".jsonl" || strings.HasSuffix(entry.Name(), "-"+sid+".jsonl")) {
				if found != "" {
					found = "!ambiguous"
					return fs.SkipAll
				}
				found = path
			}
			return nil
		})
		if found == "!ambiguous" {
			return ""
		}
	}
	return found
}
func nativeSameDirectory(a, b string) bool {
	aa, e1 := filepath.EvalSymlinks(a)
	bb, e2 := filepath.EvalSymlinks(b)
	return e1 == nil && e2 == nil && aa == bb
}
func nativePathWithin(root, path string) bool {
	root, e1 := filepath.EvalSymlinks(root)
	path, e2 := filepath.EvalSymlinks(path)
	if e1 != nil || e2 != nil {
		return false
	}
	rel, e := filepath.Rel(root, path)
	return e == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "."
}
func nativeCheckDestination(root, path string, b []byte) error {
	rel, err := filepath.Rel(root, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return errors.New("原生歷史目的路徑不合格")
	}
	for p := path; p != root; p = filepath.Dir(p) {
		fi, e := os.Lstat(p)
		if e == nil && fi.Mode()&os.ModeSymlink != 0 {
			return errors.New("原生歷史目的路徑含符號連結")
		}
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		if filepath.Dir(p) == p {
			return errors.New("原生歷史目的路徑不合格")
		}
	}
	if info, e := os.Stat(path); e == nil && info.Size() != int64(len(b)) {
		return errors.New("目的帳戶已有不同原生歷史，保留原件並改用完整交接")
	}
	existing, err := os.ReadFile(path)
	if err == nil && !bytes.Equal(existing, b) {
		return errors.New("目的帳戶已有不同原生歷史，保留原件並改用完整交接")
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
func nativeWriteExclusive(root, path string, b []byte) error {
	if err := nativeCheckDestination(root, path, b); err != nil {
		return err
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".native-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	// link 只在目的不存在時公布，不覆寫在檢查後才出現的另一份歷史。
	if err = os.Link(f.Name(), path); err != nil {
		if e := nativeCheckDestination(root, path, b); e != nil {
			return e
		}
		return fmt.Errorf("原生歷史目的檔已被其他程序建立：%w", err)
	}
	return nil
}
func nativeWriteRecord(path string, r nativeResumeRecord) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".native-record-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = f.Chmod(0600); err == nil {
		_, err = f.Write(b)
	}
	if err == nil {
		err = f.Sync()
	}
	ce := f.Close()
	if err == nil {
		err = ce
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

// 僅清理 app 自己產生的 rollout 副本；保留目前與前一份來源，最多留下四份以免反覆切換無限增長。
func nativePruneSnapshots(root, current, source string) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	type saved struct {
		path string
		info fs.FileInfo
	}
	var list []saved
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".jsonl") {
			continue
		}
		info, e := entry.Info()
		if e != nil || !info.Mode().IsRegular() {
			continue
		}
		list = append(list, saved{filepath.Join(root, entry.Name()), info})
	}
	sort.Slice(list, func(i, j int) bool { return list[i].info.ModTime().After(list[j].info.ModTime()) })
	keep := map[string]bool{current: true}
	if nativePathWithin(root, source) {
		keep[source] = true
	}
	for _, file := range list {
		if keep[file.path] {
			continue
		}
		if len(keep) < 4 {
			keep[file.path] = true
			continue
		}
		_ = os.Remove(file.path)
	}
}

// Claude 的啟動環境與 resolver 不一致時，不猜測原生逐字稿位置（完整交接仍可接手）。
func nativeClaudeProfileMatches(a *Account) bool {
	launch := a.ConfigDir
	if launch == "" {
		launch = builtInConfigDir("Claude", userHome())
	}
	resolved := a.resolveConfigDir()
	return filepath.Clean(launch) == filepath.Clean(resolved) || nativeSameDirectory(launch, resolved)
}

func nativeCodexPathAllowed(a *Account, path string) bool {
	if filepath.Ext(path) != ".jsonl" {
		return false
	}
	home := a.resolveConfigDir()
	return nativePathWithin(filepath.Join(home, "sessions"), path) || nativePathWithin(filepath.Join(home, "archived_sessions"), path)
}

// CLI 可能把接續的 rollout 改存到自己的 profile；後續換帳戶必須使用真正繼續寫入的那份。
func (h *Hub) rememberNativeCodexRollout(c *Conv, res map[string]any) {
	thread, _ := res["thread"].(map[string]any)
	path := str(thread, "path")
	if path == "" || str(thread, "id") != c.Meta.SessionID {
		return
	}
	a := h.account(c.Meta.AccountID)
	if a == nil || (!nativePathWithin(filepath.Join(h.convDir(c.Meta.ID), "native-resume"), path) && !nativeCodexPathAllowed(a, path)) {
		return
	}
	if fi, err := os.Lstat(path); err != nil || !fi.Mode().IsRegular() {
		return
	}
	_ = nativeWriteRecord(filepath.Join(h.convDir(c.Meta.ID), "native-resume.json"), nativeResumeRecord{Provider: "Codex", AccountID: a.ID, SessionID: c.Meta.SessionID, Path: path})
}
