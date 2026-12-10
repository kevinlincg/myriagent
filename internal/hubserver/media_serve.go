package hubserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func mediaHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Security-Policy", syncproto.MediaCsp)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
}
func (s *Server) serveRemoteMedia(w http.ResponseWriter, r *http.Request, purpose string, device bool) {
	mediaHeaders(w)
	row, ok := s.lookupMedia(r.PathValue("key"), purpose)
	if !ok {
		apiError(w, 404, "not_found")
		return
	}
	if purpose == "thumb" {
		q := r.URL.Query()
		size := q.Get("s")
		v := q.Get("v")
		if size != "" && size != "160" && size != "320" || len(v) > 19 || strings.IndexFunc(v, func(c rune) bool { return c < '0' || c > '9' }) >= 0 {
			apiError(w, 400, "invalid")
			return
		}
		s.serveRemoteThumb(w, r, row, device)
		return
	}
	kind, start, end, _ := syncproto.ParseRange(r.Header.Get("Range"), -1)
	full := kind == syncproto.RangeFull
	// ETag 與 suffix 只先要一個位元組，得知總長後再發真正的區間。
	if kind == syncproto.RangeSuffix || full && r.Header.Get("If-None-Match") != "" {
		probe, err := s.requestSegment(r.Context(), row, purpose, 0, 0)
		if err != nil || probe.status != 200 && probe.status != 206 {
			s.mediaFailure(w, r, row, purpose, device, probe, err)
			return
		}
		if probe.body != nil {
			_, _ = io.Copy(io.Discard, probe.body)
			probe.body.Close()
		}
		if full && probe.etag != "" && etagMatches(r.Header.Get("If-None-Match"), probe.etag) {
			w.Header().Set("ETag", probe.etag)
			w.WriteHeader(304)
			return
		}
		if probe.total == 0 {
			full = true
			kind = syncproto.RangeFull
		}
		if kind == syncproto.RangeSuffix {
			kind, start, end, _ = syncproto.ParseRange(r.Header.Get("Range"), probe.total)
		}
	}
	if full {
		start, end = 0, -1
	}
	start, end = syncproto.ClampSegment(start, end)
	reply, err := s.requestSegment(r.Context(), row, purpose, start, end)
	if err != nil || reply.status != 200 && reply.status != 206 {
		if err == nil && reply.status == 416 && reply.total >= 0 {
			w.Header().Set("Content-Range", syncproto.UnsatisfiedRange(reply.total))
			apiError(w, 416, "invalid")
			return
		}
		s.mediaFailure(w, r, row, purpose, device, reply, err)
		return
	}
	defer func() {
		if reply.body != nil {
			reply.body.Close()
		}
	}()
	total := reply.total
	if total == 0 {
		full = true
	}
	limit := int64(syncproto.MaxUnrangedBytes)
	if purpose == "file" {
		limit = syncproto.MaxUnrangedFileBytes
	}
	if full && total > limit {
		apiError(w, 413, "too_large")
		return
	}
	ct := syncproto.SafeMediaContentType(reply.contentType)
	attachment := ct == "" || purpose == "file"
	if ct == "" {
		ct = "application/octet-stream"
	}
	if purpose == "file" && reply.kind == "text" && total <= 2<<20 {
		ct = "text/plain; charset=utf-8"
		attachment = false
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("Content-Disposition", syncproto.ContentDisposition(reply.fileName, attachment))
	w.Header().Set("Accept-Ranges", "bytes")
	if reply.etag != "" {
		w.Header().Set("ETag", reply.etag)
	}
	if !device && purpose == "media" {
		w.Header().Set("Cache-Control", "private, max-age=300")
	}
	if !full {
		a, b, n, valid := syncproto.ParseContentRange(reply.contentRange)
		if !valid || a != start || n != total {
			apiError(w, 502, "bad_gateway")
			return
		}
		w.Header().Set("Content-Range", syncproto.ContentRange(a, b, total))
		w.Header().Set("Content-Length", strconv.FormatInt(b-a+1, 10))
		w.WriteHeader(206)
		if _, err := io.Copy(w, reply.body); err != nil {
			panic(http.ErrAbortHandler)
		}
		return
	}
	w.Header().Set("Content-Length", strconv.FormatInt(total, 10))
	w.WriteHeader(200)
	etag := reply.etag
	offset := int64(0)
	for {
		expected := min(int64(syncproto.MaxSegmentBytes), total-offset)
		if reply.length != expected {
			panic(http.ErrAbortHandler)
		}
		n, err := io.Copy(w, reply.body)
		reply.body.Close()
		if err != nil || n != expected {
			panic(http.ErrAbortHandler)
		}
		offset += n
		if offset >= total {
			return
		}
		from, to := syncproto.ClampSegment(offset, total-1)
		next, err := s.requestSegment(r.Context(), row, purpose, from, to)
		if err != nil || next.status != 206 || next.total != total || next.etag != etag {
			if next.body != nil {
				next.body.Close()
			}
			panic(http.ErrAbortHandler)
		}
		a, b, n, valid := syncproto.ParseContentRange(next.contentRange)
		if !valid || a != offset || n != total || b-a+1 != next.length {
			next.body.Close()
			panic(http.ErrAbortHandler)
		}
		reply = next
	}
}
func etagMatches(header, etag string) bool {
	for _, part := range strings.Split(header, ",") {
		p := strings.TrimSpace(part)
		if p == "*" || strings.TrimPrefix(p, "W/") == strings.TrimPrefix(etag, "W/") {
			return true
		}
	}
	return false
}
func (s *Server) mediaFailure(w http.ResponseWriter, r *http.Request, row mediaRefRow, purpose string, device bool, reply relayReply, err error) {
	if reply.body != nil {
		reply.body.Close()
	}
	status, code := reply.status, reply.code
	switch err {
	case errRelayOffline:
		status, code = 503, "offline"
	case errRelayBusy:
		status, code = 503, "busy"
	case errRelayTimeout:
		status, code = 504, "timeout"
	default:
		if err != nil {
			status, code = 502, "bad_gateway"
		}
	}
	if purpose == "media" && (err == errRelayOffline || err == nil && (status == 403 || status == 404)) && !strings.HasPrefix(reply.contentType, "video/") && r.Header.Get("Sec-Fetch-Dest") != "video" && r.Header.Get("Sec-Fetch-Dest") != "audio" {
		if data := s.cachedThumb(row); len(data) > 0 {
			w.Header().Set(syncproto.HdrFallback, "thumb")
			writeThumb(w, r, data, true)
			return
		}
	}
	if !device && (purpose == "media" || purpose == "thumb") && err == nil && status == 404 && r.Header.Get("Sec-Fetch-Dest") == "image" {
		w.Header().Set(syncproto.HdrFallback, "missing")
		w.Header().Set("Content-Type", "image/svg+xml")
		w.Header().Set("Cache-Control", "private, max-age=3600")
		_, _ = io.WriteString(w, `<svg xmlns="http://www.w3.org/2000/svg" width="320" height="160"><rect width="100%" height="100%" fill="#eee"/><text x="160" y="80" text-anchor="middle" fill="#666">圖片已不存在</text></svg>`)
		return
	}
	switch status {
	case 403:
		if code != "policy" && code != "forbidden" && code != "dlp" {
			code = "forbidden"
		}
	case 404:
		code = "not_found"
	case 413:
		code = "too_large"
	case 503:
		if code != "offline" {
			code = "busy"
		}
		w.Header().Set("Retry-After", "2")
	case 504:
		code = "timeout"
	default:
		status, code = 502, "bad_gateway"
	}
	apiError(w, status, code)
}
func validThumb(data []byte) bool {
	if len(data) == 0 || len(data) > 512<<10 {
		return false
	}
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	return err == nil && (kind == "png" || kind == "jpeg") && cfg.Width > 0 && cfg.Height > 0 && cfg.Width <= 1024 && cfg.Height <= 1024
}
func writeThumb(w http.ResponseWriter, r *http.Request, data []byte, noStore bool) {
	sum := sha256.Sum256(data)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`
	w.Header().Set("ETag", etag)
	if !noStore {
		w.Header().Set("Cache-Control", "private, max-age=300")
	}
	if etagMatches(r.Header.Get("If-None-Match"), etag) {
		w.WriteHeader(304)
		return
	}
	w.Header().Set("Content-Type", http.DetectContentType(data))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}
func (s *Server) serveRemoteThumb(w http.ResponseWriter, r *http.Request, row mediaRefRow, device bool) {
	if data := s.cachedThumb(row); len(data) > 0 {
		writeThumb(w, r, data, device)
		return
	}
	reply, err := s.requestSegment(r.Context(), row, "thumb", 0, 0)
	if err != nil || reply.status != 200 {
		s.mediaFailure(w, r, row, "thumb", device, reply, err)
		return
	}
	defer reply.body.Close()
	data, readErr := io.ReadAll(io.LimitReader(reply.body, (512<<10)+1))
	if readErr != nil || !validThumb(data) {
		apiError(w, 502, "bad_gateway")
		return
	}
	s.saveThumb(row, data)
	writeThumb(w, r, data, device)
}
