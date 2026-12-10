package hubserver

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 每段以 io.Pipe 直通，不把整份檔案放在記憶體。名額以來源連線計，排隊最多十秒。
type relayPool struct {
	mu     sync.Mutex
	active map[string]*relayWait
	counts map[*deviceConn]int
	queue  []*relayTicket
}
type relayTicket struct {
	conn    *deviceConn
	ready   chan struct{}
	granted bool
}
type relayWait struct {
	conn     *deviceConn
	ready    chan relayReply
	ctx      context.Context
	cancel   context.CancelFunc
	used     bool
	purpose  string
	from, to int64
}
type relayReply struct {
	status                                                int
	total, length                                         int64
	contentType, etag, fileName, kind, code, contentRange string
	body                                                  *io.PipeReader
}

var relayPools sync.Map
var relayQueueWait = 10 * time.Second
var relayFirstByteWait = 15 * time.Second

func relaysOf(s *Server) *relayPool {
	p := &relayPool{active: map[string]*relayWait{}, counts: map[*deviceConn]int{}}
	v, _ := relayPools.LoadOrStore(s, p)
	return v.(*relayPool)
}
func init() {
	registerRoute("PUT /api/v1/device/relay/{relayId}", func(s *Server) http.HandlerFunc { return s.handleRelayPut })
}

// acquire 的總數包括已發名額還沒登記 active 的請求。
func (p *relayPool) acquire(ctx context.Context, c *deviceConn) bool {
	t := &relayTicket{conn: c, ready: make(chan struct{})}
	p.mu.Lock()
	p.queue = append(p.queue, t)
	p.dispatchSlots()
	p.mu.Unlock()
	timer := time.NewTimer(relayQueueWait)
	defer timer.Stop()
	select {
	case <-t.ready:
		return true
	case <-ctx.Done():
	case <-c.peer.Done():
	case <-timer.C:
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if t.granted {
		p.counts[c]--
		p.dispatchSlots()
		return false
	}
	for i, x := range p.queue {
		if x == t {
			p.queue = append(p.queue[:i], p.queue[i+1:]...)
			break
		}
	}
	return false
}
func (p *relayPool) dispatchSlots() {
	total := 0
	for _, n := range p.counts {
		total += n
	}
	for i := 0; i < len(p.queue) && total < syncproto.MaxConcurrentRelays; i++ {
		t := p.queue[i]
		if p.counts[t.conn] >= syncproto.MaxConcurrentPerDevice {
			continue
		}
		p.queue = append(p.queue[:i], p.queue[i+1:]...)
		i--
		p.counts[t.conn]++
		total++
		t.granted = true
		close(t.ready)
	}
}
func (p *relayPool) release(c *deviceConn, id string) {
	p.mu.Lock()
	delete(p.active, id)
	p.counts[c]--
	if p.counts[c] == 0 {
		delete(p.counts, c)
	}
	p.dispatchSlots()
	p.mu.Unlock()
}

var errRelayOffline = errors.New("offline")
var errRelayBusy = errors.New("busy")
var errRelayTimeout = errors.New("timeout")

func (s *Server) requestSegment(ctx context.Context, row mediaRefRow, purpose string, from, to int64) (relayReply, error) {
	g := s.gw
	g.mu.Lock()
	d := g.devices[row.dev]
	var c *deviceConn
	if d != nil && d.row.RevokedAt == 0 && !d.row.Removed && hasFeature(d.conn, syncproto.FeatureMedia) {
		c = d.conn
	}
	g.mu.Unlock()
	if c == nil {
		return relayReply{}, errRelayOffline
	}
	p := relaysOf(s)
	if !p.acquire(ctx, c) {
		return relayReply{}, errRelayBusy
	}
	id := syncproto.NewMediaRef()
	rctx, cancel := context.WithCancel(ctx)
	wait := &relayWait{conn: c, ready: make(chan relayReply, 1), ctx: rctx, cancel: cancel, purpose: purpose, from: from, to: to}
	p.mu.Lock()
	p.active[id] = wait
	p.mu.Unlock()
	cleanup := func() { cancel(); p.release(c, id) }
	end := to
	msg := syncproto.MediaRequest{RelayID: id, Ref: row.ref, Purpose: purpose, Range: &syncproto.MediaRange{Start: from, End: &end}, Size: 320}
	if purpose == "thumb" {
		msg.Range = nil
	}
	if err := c.peer.Send(ctx, syncproto.MMediaRequest, msg); err != nil {
		cleanup()
		return relayReply{}, errRelayOffline
	}
	timer := time.NewTimer(relayFirstByteWait)
	defer timer.Stop()
	select {
	case reply := <-wait.ready:
		// PUT 持續寫入時保留名額，瀏覽器關閉 body 才釋放。
		if reply.body == nil {
			cleanup()
			return reply, nil
		}
		reader := reply.body
		wrappedR, wrappedW := io.Pipe()
		go func() { _, err := io.Copy(wrappedW, reader); reader.Close(); wrappedW.CloseWithError(err); cleanup() }()
		reply.body = wrappedR
		return reply, nil
	case <-ctx.Done():
		cleanup()
		return relayReply{}, ctx.Err()
	case <-c.peer.Done():
		cleanup()
		return relayReply{}, errRelayOffline
	case <-timer.C:
		cleanup()
		return relayReply{}, errRelayTimeout
	}
}
func (s *Server) handleRelayPut(w http.ResponseWriter, r *http.Request) {
	dev, ok := s.deviceAuth(w, r)
	if !ok {
		return
	}
	p := relaysOf(s)
	id := r.PathValue("relayId")
	p.mu.Lock()
	wait := p.active[id]
	if wait == nil || wait.conn.id != dev || wait.used {
		p.mu.Unlock()
		apiError(w, 404, "not_found")
		return
	}
	wait.used = true
	p.mu.Unlock()
	select {
	case <-wait.ctx.Done():
		apiError(w, 410, "gone")
		return
	default:
	}
	bad := func(status int, code string) {
		select {
		case wait.ready <- relayReply{status: 502, code: "bad_gateway"}:
		default:
		}
		apiError(w, status, code)
	}
	status, err := strconv.Atoi(r.Header.Get(syncproto.HdrStatus))
	if err != nil {
		bad(400, "invalid")
		return
	}
	switch status {
	case 200, 206, 403, 404, 413, 416, 503:
	default:
		bad(400, "invalid")
		return
	}
	reply := relayReply{status: status, length: r.ContentLength, contentType: r.Header.Get("Content-Type"), etag: r.Header.Get("ETag"), fileName: syncproto.DecodeFileName(r.Header.Get(syncproto.HdrFileName)), kind: r.Header.Get(syncproto.HdrContentKind), code: r.Header.Get(syncproto.HdrMediaError), contentRange: r.Header.Get("Content-Range"), total: -1}
	if v := r.Header.Get(syncproto.HdrTotalLength); v != "" {
		n, e := strconv.ParseInt(v, 10, 64)
		if e != nil || n < 0 {
			bad(400, "invalid")
			return
		}
		reply.total = n
	}
	if r.ContentLength < 0 || r.ContentLength > syncproto.MaxSegmentBytes {
		bad(413, "too_large")
		return
	}
	if status != 200 && status != 206 {
		if r.ContentLength != 0 {
			bad(400, "invalid")
			return
		}
		select {
		case wait.ready <- reply:
		case <-wait.ctx.Done():
			apiError(w, 410, "gone")
			return
		}
		w.WriteHeader(204)
		return
	}
	if reply.total < 0 {
		bad(400, "invalid")
		return
	}
	if status == 206 {
		a, b, total, valid := syncproto.ParseContentRange(reply.contentRange)
		if !valid || total != reply.total || b-a+1 != r.ContentLength || a != wait.from || b != min(wait.to, total-1) {
			bad(400, "invalid")
			return
		}
	}
	if status == 200 && (r.ContentLength != reply.total || wait.purpose != "thumb" && reply.total != 0) {
		bad(400, "invalid")
		return
	}
	rd, wr := io.Pipe()
	reply.body = rd
	// 第一個位元組確實到達後才通知瀏覽器，不能只靠裝置送來的標頭取消首位元組期限。
	stop := context.AfterFunc(wait.ctx, func() {
		wr.CloseWithError(wait.ctx.Err())
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		r.Body.Close()
	})
	defer stop()
	var first [1]byte
	n, readErr := r.Body.Read(first[:])
	if r.ContentLength > 0 && (n == 0 || readErr != nil && readErr != io.EOF) {
		rd.Close()
		wr.Close()
		bad(400, "invalid")
		return
	}
	select {
	case wait.ready <- reply:
	case <-wait.ctx.Done():
		rd.Close()
		wr.Close()
		apiError(w, 410, "gone")
		return
	}
	written := int64(0)
	if n > 0 {
		_, err = wr.Write(first[:n])
		written = int64(n)
	}
	if err == nil {
		var count int64
		count, err = io.Copy(wr, io.LimitReader(r.Body, syncproto.MaxSegmentBytes+1-written))
		written += count
	}
	if err == nil && written != r.ContentLength {
		err = io.ErrUnexpectedEOF
	}
	wr.CloseWithError(err)
	if err != nil {
		apiError(w, 400, "invalid")
		return
	}
	w.WriteHeader(204)
}
