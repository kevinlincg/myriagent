package agent

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

const remoteFileDenied = "這個檔案不能從網頁讀取"
const remoteFileOutside = "這個檔案不在對話的資料夾裡"

func init() {
	for _, name := range []string{"fileFetch", "listFiles", "fileSearch"} {
		name := name
		registerRemoteExec(name, nil, func(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
			return r.mediaFiles(name, cmd, v)
		})
	}
}
func mediaInScope(roots []string, path string) bool {
	if !isLocalPath(path) {
		return false
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err == nil && (rel == "." || filepath.IsLocal(rel)) {
			return true
		}
	}
	return false
}
func (r *syncRemote) mediaFiles(name string, cmd map[string]any, v *View) (string, string) {
	h := r.s.h
	h.mu.Lock()
	c := r.s.convByServerID(str(cmd, "conversationId"))
	if c == nil {
		h.mu.Unlock()
		return syncproto.CodeNotOwner, "這台沒有這個對話"
	}
	roots := []string{c.workDir(h), h.attachmentDir(c.Meta.ID)}
	blocked := h.mediaBlockedRoots()
	local := c.Meta.ID
	root := roots[0]
	h.mu.Unlock()
	result := map[string]any{"type": map[string]string{"fileFetch": "fileRef", "listFiles": "files", "fileSearch": "fileSearch"}[name], "conversationId": local, "requestId": cmd["requestId"], "error": nil}
	send := func() { h.mu.Lock(); h.sendTo(v, result); h.mu.Unlock() }
	if name == "fileFetch" {
		path := str(cmd, "path")
		exportDir := ""
		h.mu.Lock()
		for _, it := range c.Items {
			if declaredMediaPath(it, path) {
				exportDir = h.attachmentDir(c.Meta.ID)
				break
			}
		}
		if h.conversationOutput(c, path) {
			roots = append(roots, h.convDir(c.Meta.ID))
		}
		if declaredOutputFile(c.Items, path, blocked) {
			roots = append(roots, filepath.Dir(path))
		}
		h.mu.Unlock()
		if exportDir != "" {
			if exported, err := exportBrainImage(path, exportDir); err == nil {
				path = exported
			}
		}
		if !mediaInScope(roots, path) {
			result["error"] = remoteFileOutside
			send()
			return "", ""
		}
		f, err := openScopedMedia(roots, path, blocked...)
		if err != nil {
			result["error"] = remoteFileDenied
			send()
			return "", ""
		}
		fi, _ := f.Stat()
		_, _, err = readRemoteFile(f, fi.Size())
		f.Close()
		if err != nil {
			result["error"] = remoteFileDenied
			send()
			return "", ""
		}
		h.mu.Lock()
		ref := h.issueMediaRef(c, "@file", path, "")
		h.mu.Unlock()
		if ref == "" {
			result["error"] = remoteFileDenied
		} else {
			result["ref"] = ref
			result["name"] = filepath.Base(path)
			result["size"] = fi.Size()
			result["expiresAt"] = time.Now().Add(15 * time.Minute).UnixMilli()
		}
		send()
		return "", ""
	}
	path := str(cmd, "path")
	if path == "" {
		path = root
	}
	if !mediaInScope(roots, path) || mediaInScope(blocked, path) || forbiddenMediaName(path) {
		return syncproto.CodePolicy, "這個資料夾不在對話的範圍裡"
	}
	if name == "listFiles" {
		// os.Root 限制目錄讀取，列出來的連結也要再過同一個守門員。
		rel, _ := filepath.Rel(root, path)
		if !filepath.IsLocal(rel) && rel != "." {
			root = roots[1]
			rel, _ = filepath.Rel(root, path)
		}
		des, err := openScopedPath(roots, path, true, blocked...)
		if err != nil {
			return syncproto.CodePolicy, "不能讀取這個資料夾"
		}
		entries, err := des.ReadDir(fileMaxEntries + 1)
		des.Close()
		if err != nil && err != io.EOF {
			return syncproto.CodePolicy, "不能讀取這個資料夾"
		}
		out := []any{}
		for _, d := range entries {
			if len(out) >= fileMaxEntries {
				break
			}
			p := filepath.Join(path, d.Name())
			if forbiddenMediaName(p) || mediaInScope(blocked, p) {
				continue
			}
			fi, err := d.Info()
			if err != nil || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			kind := classifyForBrowser(d.Name())
			if d.IsDir() {
				kind = "dir"
			}
			entry := map[string]any{"name": d.Name(), "path": p, "kind": kind, "size": fi.Size(), "modified": fi.ModTime().UnixMilli(), "hidden": strings.HasPrefix(d.Name(), ".")}
			if isDisplayableMedia(p) && !d.IsDir() {
				h.mu.Lock()
				ref := h.issueMediaRef(c, "@list", p, "", fi.ModTime().String()+":"+strconv.FormatInt(fi.Size(), 10))
				h.mu.Unlock()
				entry["ref"] = ref
				entry["ver"] = fi.ModTime().UnixMilli()
			}
			out = append(out, entry)
		}
		result["entries"] = out
		result["path"] = path
		result["root"] = root
		var parent any
		if filepath.Clean(path) != filepath.Clean(root) {
			parent = filepath.Dir(path)
		}
		result["parent"] = parent
		result["truncated"] = len(entries) > fileMaxEntries
		send()
		return "", ""
	}
	check, err := openScopedPath(roots, root, true, blocked...)
	if err != nil {
		return syncproto.CodePolicy, "不能讀取這個資料夾"
	}
	check.Close()
	results := searchFiles(fileIndexes.get(root), root, str(cmd, "query"), fileMaxResults)
	out := []any{}
	for _, x := range results {
		b, _ := json.Marshal(x)
		var entry map[string]any
		_ = json.Unmarshal(b, &entry)
		p, _ := entry["fullPath"].(string)
		if forbiddenMediaName(p) || mediaInScope(blocked, p) {
			continue
		}
		out = append(out, entry)
	}
	result["query"] = cmd["query"]
	result["results"] = out
	send()
	return "", ""
}

// 文字整份掃描；未知編碼與 UTF-16/32 也掃描，只有已知的二進位格式可用 512 MB 上限。
func readRemoteFile(f *os.File, size int64) (data []byte, text bool, err error) {
	if size < 0 || size > 512<<20 {
		return nil, false, os.ErrPermission
	}
	head := make([]byte, min(size, 64<<10))
	n, e := f.ReadAt(head, 0)
	if e != nil && e != io.EOF {
		return nil, false, e
	}
	head = head[:n]
	binaryKnown := bytes.HasPrefix(head, []byte("PK\x03\x04")) || bytes.HasPrefix(head, []byte("\x89PNG")) || bytes.HasPrefix(head, []byte("\xff\xd8\xff")) || bytes.HasPrefix(head, []byte("GIF8")) || bytes.HasPrefix(head, []byte("%PDF-")) || len(head) > 12 && string(head[4:8]) == "ftyp"
	if binaryKnown {
		return nil, false, nil
	}
	if size > 20<<20 {
		return nil, false, os.ErrPermission
	}
	data, err = io.ReadAll(io.NewSectionReader(f, 0, size))
	if err == nil && int64(len(data)) != size {
		err = io.ErrUnexpectedEOF
	}
	if err != nil {
		return nil, false, err
	}
	decoded := decodeRemoteText(data)
	if mediaHasCredential(decoded, 0) {
		return nil, false, os.ErrPermission
	}
	return data, utf8.Valid(data) && !bytes.ContainsRune(data, 0), nil
}
func decodeRemoteText(data []byte) string {
	if len(data) >= 4 && (bytes.HasPrefix(data, []byte{0xff, 0xfe, 0, 0}) || bytes.HasPrefix(data, []byte{0, 0, 0xfe, 0xff})) {
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0 {
			order = binary.BigEndian
		}
		out := []rune{}
		for i := 4; i+3 < len(data); i += 4 {
			r := rune(order.Uint32(data[i : i+4]))
			if utf8.ValidRune(r) {
				out = append(out, r)
			}
		}
		return string(out)
	}
	if len(data) >= 2 && (bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff})) {
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0xfe {
			order = binary.BigEndian
		}
		units := make([]uint16, 0, len(data)/2)
		for i := 2; i+1 < len(data); i += 2 {
			units = append(units, order.Uint16(data[i:i+2]))
		}
		return string(utf16.Decode(units))
	}
	return string(data)
}

var credentialText = regexp.MustCompile(`(?i)(-----BEGIN[ A-Z0-9]{0,64}PRIVATE KEY|(?:access[_-]?token|refresh[_-]?token|auth[_-]?token|id_token|session[_-]?token|client[_-]?secret|api[_-]?key|password|passwd|secret[_-]?access[_-]?key|private[_-]?key|authorization)["'\\\s]*[:=]["'\\\s]*[^\s"']+|Bearer\s+[A-Za-z0-9._~+/=\-]{16}|__Host-myriagenthub[^=\s]*=[^\s;]+|extraheader[^=\s]*[ =]+[^\s]+|sk-(?:ant-[A-Za-z0-9]{1,16}-|proj-|svcacct-|admin-)|github_pat_|(?:gh[pousr]_|xox[a-z]-|ch[ad]_)[A-Za-z0-9_-]{10,}|ya29\.[A-Za-z0-9_-]{20}|1//0[A-Za-z0-9_-]{20}|xai-[A-Za-z0-9]{20}|sk-[A-Za-z0-9]{40}|(?:AKIA|ASIA)[A-Z0-9]{16}|AIza[A-Za-z0-9_-]{35}|eyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10}|[a-z][a-z0-9+.\-]{1,15}://[^/\s]+:[^/\s]+@)`)

var credentialBase64 = regexp.MustCompile(`[A-Za-z0-9+/]{16}(?:[A-Za-z0-9+/]|[ \t\r\n])*={0,2}`)

func mediaHasCredential(text string, depth int) bool {
	if credentialText.MatchString(text) {
		return true
	}
	if depth >= 2 {
		return false
	}
	for _, b := range credentialBase64.FindAllString(text, -1) {
		b = strings.Join(strings.Fields(b), "")
		if len(b) < 64 {
			continue
		}
		if len(b) > 87380 {
			b = b[:87380]
		}
		decoded, err := base64.StdEncoding.DecodeString(b)
		if err != nil {
			decoded, err = base64.RawStdEncoding.DecodeString(b)
		}
		if err == nil {
			lower := strings.ToLower(decodeRemoteText(decoded))
			for _, field := range []string{"access_token", "accesstoken", "refresh_token", "refreshtoken", "id_token", "session_token", "sessiontoken", "client_secret", "clientsecret", "api_key", "api-key", "apikey", "private_key", "privatekey", "secret_access_key", "secretaccesskey", "client-key-data", "password", "passwd", "auths"} {
				if strings.Contains(lower, field) {
					return true
				}
			}
			if mediaHasCredential(decodeRemoteText(decoded), depth+1) {
				return true
			}
		}
	}
	return false
}
func forbiddenMediaName(path string) bool {
	for _, part := range strings.Split(strings.ToLower(filepath.Clean(path)), string(filepath.Separator)) {
		if strings.HasPrefix(part, ".claude") || strings.HasPrefix(part, ".codex") || part == ".ssh" || part == ".aws" || part == ".git" || part == ".config" || part == "keychains" || part == "google" || part == "chromium" || part == "firefox" || part == "safari" {
			return true
		}
		for _, pattern := range []string{".credentials.json", "auth.json", "*.pfx", "*.p12", "*.pem", "*.key", "*.ppk", "*.kdbx", "*.jks", "*.keystore", "id_rsa*", "id_dsa*", "id_ecdsa*", "id_ed25519*", ".env*", "appsettings*.json", "*.config", "*.publishsettings", ".npmrc", ".git-credentials", ".netrc", "_netrc", ".pgpass", ".pypirc", ".htpasswd", ".dockercfg", "credentials", "secrets.json"} {
			if match, _ := filepath.Match(pattern, part); match {
				return true
			}
		}
	}
	return false
}

// 對話目錄中的代理輸出可以下載；程式的 metadata、fork 原文與隱藏檔仍拒絕。
func (h *Hub) conversationOutput(c *Conv, path string) bool {
	rel, err := filepath.Rel(h.convDir(c.Meta.ID), path)
	if err != nil || !filepath.IsLocal(rel) {
		return false
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if strings.HasPrefix(parts[0], ".") || parts[0] == "fork-source" || strings.Contains(parts[0], ".json") {
		return false
	}
	return !forbiddenMediaName(path)
}

// 帳戶可以使用自訂設定資料夾，不能只靠 .claude/.codex 的名稱判斷。
func (h *Hub) mediaBlockedRoots() []string {
	out := []string{}
	for _, a := range h.accounts {
		if p := a.resolveConfigDir(); p != "" {
			if real, e := filepath.EvalSymlinks(p); e == nil {
				p = real
			}
			out = append(out, p)
		}
	}
	return out
}
