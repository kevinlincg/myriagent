package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"html"
	"image"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

type localMediaRef struct {
	Ref, Conv, Item, Path, Attachment string
	Created                           int64
	GoneUntil                         int64
	Version                           string
}
type localMediaIndex struct {
	refs   map[string]localMediaRef
	loaded bool
	sem    chan struct{}
}

var localMediaIndexes sync.Map

func mediaIndex(h *Hub) *localMediaIndex {
	m := &localMediaIndex{refs: map[string]localMediaRef{}, sem: make(chan struct{}, 20)}
	v, _ := localMediaIndexes.LoadOrStore(h, m)
	return v.(*localMediaIndex)
}
func (h *Hub) mediaRefFile() string { return filepath.Join(h.root, "sync", "media-refs.json") }
func (h *Hub) loadMediaRefs() *localMediaIndex {
	m := mediaIndex(h)
	if !m.loaded {
		m.loaded = true
		b, _ := os.ReadFile(h.mediaRefFile())
		_ = json.Unmarshal(b, &m.refs)
		if m.refs == nil {
			m.refs = map[string]localMediaRef{}
		}
	}
	return m
}
func (h *Hub) issueMediaRef(c *Conv, item, path, att string, versions ...string) string {
	version := ""
	if len(versions) > 0 {
		version = versions[0]
	}
	m := h.loadMediaRefs()
	for ref, row := range m.refs {
		age := time.Since(time.UnixMilli(row.Created))
		if row.Item == "@file" && age >= 15*time.Minute || row.Item == "@list" && age >= 30*24*time.Hour {
			delete(m.refs, ref)
			continue
		}
		if item != "@file" && row.Conv == c.Meta.ID && row.Item == item && row.Path == path && row.Attachment == att && row.Version == version {
			return ref
		}
	}
	ref := syncproto.NewMediaRef()
	m.refs[ref] = localMediaRef{Ref: ref, Conv: c.Meta.ID, Item: item, Path: path, Attachment: att, Version: version, Created: time.Now().UnixMilli()}
	b, err := json.Marshal(m.refs)
	if err != nil {
		return ""
	}
	_ = os.MkdirAll(filepath.Dir(h.mediaRefFile()), 0700)
	tmp := h.mediaRefFile() + ".tmp"
	if os.WriteFile(tmp, b, 0600) != nil || os.Rename(tmp, h.mediaRefFile()) != nil {
		delete(m.refs, ref)
		return ""
	}
	return ref
}

var localMediaURL = regexp.MustCompile(`(^|[="'\s(])(/(?:media|thumb)\?[^\s"'<>]+)`)

func init() {
	registerWireItemHook(func(s *syncer, c *Conv, m map[string]any) {
		if s == nil || c == nil {
			return
		}
		s.mu.Lock()
		dev := ""
		if s.cfg != nil {
			dev = s.cfg.DeviceID
		}
		s.mu.Unlock()
		if dev == "" {
			return
		}
		item, _ := m["id"].(string)
		refs := []any{}
		seen := map[string]bool{}
		issue := func(path, att string) string {
			if !isLocalPath(path) || !isDisplayableMedia(path) {
				return ""
			}
			ref := s.h.issueMediaRef(c, item, path, att)
			if ref != "" && !seen[ref] {
				seen[ref] = true
				refs = append(refs, ref)
			}
			return ref
		}
		if atts, ok := m["attachments"].([]any); ok {
			for _, v := range atts {
				a, ok := v.(map[string]any)
				if !ok {
					continue
				}
				path, _ := a["path"].(string)
				att, _ := a["id"].(string)
				ref := issue(path, att)
				delete(a, "path")
				delete(a, "url")
				delete(a, "thumbUrl")
				if ref != "" {
					key := syncproto.MediaKey(dev, ref)
					a["ref"] = ref
					a["url"] = "/m/" + key
					a["thumbUrl"] = "/t/" + key + "?s=320"
				}
			}
		}
		for _, field := range []string{"html", "detailHtml"} {
			if text, ok := m[field].(string); ok {
				m[field] = localMediaURL.ReplaceAllStringFunc(text, func(raw string) string {
					parts := localMediaURL.FindStringSubmatch(raw)
					boundary := parts[1]
					raw = parts[2]
					u, err := url.Parse(html.UnescapeString(raw))
					if err != nil {
						return boundary
					}
					if u.Query().Get("path") == "" {
						return boundary + raw
					}
					ref := issue(u.Query().Get("path"), "")
					if ref == "" {
						return boundary
					}
					prefix := "/m/"
					suffix := ""
					if u.Path == "/thumb" {
						prefix = "/t/"
						suffix = "?s=320"
					}
					return boundary + prefix + syncproto.MediaKey(dev, ref) + suffix
				})
			}
		}
		if len(refs) > 0 {
			m["mediaRefs"] = refs
		}
	})
	registerSyncMsg(syncproto.MMediaRequest, func(s *syncer, conn *syncConn, data json.RawMessage) {
		var req syncproto.MediaRequest
		if json.Unmarshal(data, &req) != nil || !syncproto.IsMediaRef(req.RelayID) || !syncproto.IsMediaRef(req.Ref) {
			return
		}
		go s.answerMedia(conn, req)
	})
}

// 媒體只從此對話的附件資料夾與工作資料夾開啟；os.Root 防止連結或重新命名越出範圍。
func openScopedMedia(roots []string, path string, blocked ...string) (*os.File, error) {
	return openScopedPath(roots, path, false, blocked...)
}
func openScopedPath(roots []string, path string, wantDir bool, blocked ...string) (*os.File, error) {
	if !isLocalPath(path) {
		return nil, os.ErrPermission
	}
	clean := filepath.Clean(path)
	if forbiddenMediaName(clean) {
		return nil, os.ErrPermission
	}
	for _, root := range roots {
		rel, err := filepath.Rel(root, clean)
		if err != nil || !(filepath.IsLocal(rel) || wantDir && rel == ".") {
			continue
		}
		realRoot, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		canonicalBlocked := make([]string, 0, len(blocked))
		for _, p := range blocked {
			if real, e := filepath.EvalSymlinks(p); e == nil {
				p = real
			}
			canonicalBlocked = append(canonicalBlocked, p)
		}
		if mediaInScope(canonicalBlocked, filepath.Join(realRoot, rel)) {
			continue
		}
		f, err := openMediaBeneath(realRoot, rel)
		if err == nil {
			fi, e := f.Stat()
			if e == nil && (wantDir && fi.IsDir() || !wantDir && fi.Mode().IsRegular()) {
				return f, nil
			}
			f.Close()
		}
	}
	return nil, os.ErrPermission
}
func (s *syncer) answerMedia(conn *syncConn, req syncproto.MediaRequest) {
	h := s.h
	idx := mediaIndex(h)
	select {
	case idx.sem <- struct{}{}:
		defer func() { <-idx.sem }()
	default:
		s.putMedia(conn, req, 503, "busy", nil, nil)
		return
	}
	h.mu.Lock()
	m := h.loadMediaRefs()
	row, ok := m.refs[req.Ref]
	c := h.convs[row.Conv]
	var roots []string
	blocked := h.mediaBlockedRoots()
	path := row.Path
	exportDir := ""
	if ok && c != nil {
		found := row.Item == "@list" && time.Since(time.UnixMilli(row.Created)) < 30*24*time.Hour || row.Item == "@file" && req.Purpose == "file" && time.Since(time.UnixMilli(row.Created)) < 15*time.Minute
		for _, item := range c.Items {
			if item.ID != row.Item {
				continue
			}
			found = true
			if row.Attachment != "" {
				found = false
				for _, a := range item.Attachments {
					if a.ID == row.Attachment {
						path = a.Path
						found = true
						break
					}
				}
			}
			break
		}
		ok = found
		send, meta := syncPublishPolicy(h, c)
		ok = ok && send && !meta
		roots = []string{h.attachmentDir(c.Meta.ID), c.workDir(h)}
		if row.Attachment == "" && row.Item != "@file" && row.Item != "@list" && isDisplayableMedia(path) {
			for _, it := range c.Items {
				if it.ID == row.Item && declaredMediaPath(it, path) {
					exportDir = h.attachmentDir(c.Meta.ID)
				}
				if it.ID == row.Item && declaredOutputFile([]*Item{it}, path, blocked) {
					roots = append(roots, filepath.Dir(path))
					break
				}
			}
		}
		if req.Purpose == "file" && declaredOutputFile(c.Items, path, blocked) {
			roots = append(roots, filepath.Dir(path))
		}
		if req.Purpose == "file" && h.conversationOutput(c, path) {
			roots = append(roots, h.convDir(c.Meta.ID))
		}
	} else {
		ok = false
	}
	h.mu.Unlock()
	if !ok {
		s.putMedia(conn, req, 404, "not_found", nil, nil)
		return
	}
	s.mu.Lock()
	if s.cfg == nil || s.conn != conn {
		s.mu.Unlock()
		return
	}
	local := s.cfg.Local
	s.mu.Unlock()
	if req.Purpose != "thumb" && (local.Paused || local.RemotePaused || local.RemoteControlLevel == "" || local.RemoteControlLevel == "Off") {
		s.putMedia(conn, req, 403, "policy", nil, nil)
		return
	}
	if req.Purpose != "thumb" && req.Purpose != "media" && req.Purpose != "file" {
		s.putMedia(conn, req, 404, "not_found", nil, nil)
		return
	}
	if exportDir != "" {
		if exported, err := exportBrainImage(path, exportDir); err == nil {
			path = exported
		}
	}
	f, err := openScopedMedia(roots, path, blocked...)
	if err != nil {
		status, code := 403, "forbidden"
		if _, e := os.Stat(path); os.IsNotExist(e) {
			status, code = 404, "not_found"
		}
		s.putMedia(conn, req, status, code, nil, nil)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		s.putMedia(conn, req, 404, "not_found", nil, nil)
		return
	}
	headers := http.Header{}
	headers.Set("Content-Type", mediaContentType(path))
	headers.Set(syncproto.HdrFileName, syncproto.EncodeFileName(filepath.Base(path)))
	headers.Set(syncproto.HdrTotalLength, strconv.FormatInt(fi.Size(), 10))
	sum := sha256.Sum256([]byte(strconv.FormatInt(fi.Size(), 10) + ":" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)))
	headers.Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
	if req.Purpose == "thumb" {
		// 以已開好的受限檔案解碼，避免檢查後改成指向秘密檔的連結。
		if fi.Size() > 64<<20 {
			s.putMedia(conn, req, 413, "too_large", nil, nil)
			return
		}
		data, err := io.ReadAll(io.LimitReader(f, (64<<20)+1))
		if err != nil {
			s.putMedia(conn, req, 404, "not_found", nil, nil)
			return
		}
		img := decodeMediaImage(data)
		if img == nil {
			s.putMedia(conn, req, 404, "not_found", nil, nil)
			return
		}
		b := encodeThumb(img, 320)
		if len(b) > 512<<10 {
			s.putMedia(conn, req, 413, "too_large", nil, nil)
			return
		}
		headers.Set("Content-Type", "image/png")
		headers.Set(syncproto.HdrTotalLength, strconv.Itoa(len(b)))
		s.putMedia(conn, req, 200, "", headers, bytes.NewReader(b))
		return
	}
	start, end := int64(0), fi.Size()-1
	status := 200
	if req.Range != nil {
		start = req.Range.Start
		if start < 0 {
			s.putMedia(conn, req, 404, "not_found", nil, nil)
			return
		}
		end = fi.Size() - 1
		if req.Range.End != nil {
			end = min(end, *req.Range.End)
		}
		if fi.Size() > 0 && start >= fi.Size() {
			s.putMedia(conn, req, 416, "", headers, nil)
			return
		}
		start, end = syncproto.ClampSegment(start, end)
		end = min(end, fi.Size()-1)
		status = 206
		if fi.Size() == 0 {
			status = 200
			start = 0
			end = -1
		} else {
			headers.Set("Content-Range", syncproto.ContentRange(start, end, fi.Size()))
		}
	}
	if req.Purpose == "file" {
		if row.Item != "@file" {
			s.putMedia(conn, req, 404, "not_found", nil, nil)
			return
		}
		data, text, err := readRemoteFile(f, fi.Size())
		if err != nil {
			s.putMedia(conn, req, 403, "dlp", nil, nil)
			return
		}
		kind := "binary"
		if text {
			kind = "text"
		}
		headers.Set(syncproto.HdrContentKind, kind)
		if data != nil {
			s.putMedia(conn, req, status, "", headers, bytes.NewReader(data[start:end+1]))
			return
		}
	}
	n := end - start + 1
	if n < 0 {
		n = 0
	}
	if n > syncproto.MaxSegmentBytes {
		s.putMedia(conn, req, 413, "too_large", nil, nil)
		return
	}
	s.putMedia(conn, req, status, "", headers, io.NewSectionReader(f, start, n))
}
func (s *syncer) putMedia(conn *syncConn, req syncproto.MediaRequest, status int, code string, headers http.Header, body io.Reader) {
	s.mu.Lock()
	current := s.conn == conn
	s.mu.Unlock()
	if !current {
		return
	}
	var data []byte
	if body != nil {
		var err error
		data, err = io.ReadAll(io.LimitReader(body, syncproto.MaxSegmentBytes+1))
		if err != nil || len(data) > syncproto.MaxSegmentBytes {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	resp, err := s.deviceDo(ctx, func(origin string) (*http.Request, error) {
		r, e := http.NewRequest("PUT", origin+"/api/v1/device/relay/"+req.RelayID, bytes.NewReader(data))
		if e != nil {
			return nil, e
		}
		if headers != nil {
			r.Header = headers.Clone()
		}
		r.Header.Set(syncproto.HdrStatus, strconv.Itoa(status))
		if code != "" {
			r.Header.Set(syncproto.HdrMediaError, code)
		}
		return r, nil
	})
	if err == nil {
		resp.Body.Close()
	}
}

func decodeMediaImage(data []byte) image.Image {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > 100000000/cfg.Height {
		return nil
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	return img
}

func (h *Hub) saveMediaRefs() {
	m := h.loadMediaRefs()
	b, err := json.Marshal(m.refs)
	if err != nil {
		return
	}
	_ = os.MkdirAll(filepath.Dir(h.mediaRefFile()), 0700)
	tmp := h.mediaRefFile() + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		_ = os.Rename(tmp, h.mediaRefFile())
	}
}
