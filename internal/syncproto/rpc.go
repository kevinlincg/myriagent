package syncproto

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// 線上格式（Go 版取代 C# 的 SignalR；兩端都是我們的程式）：每個 WebSocket 文字框是一個 JSON 物件
//   {"t":"call","id":7,"m":"Hello","d":{…}}   呼叫，對方以同一個 id 回 ret
//   {"t":"ret","id":7,"d":{…}}                 成功的回應
//   {"t":"ret","id":7,"e":"invalid"}           失敗：e 是錯誤代碼（同 C# 的 HubException 代碼）
//   {"t":"msg","m":"Command","d":{…}}         單向訊息
// 收到的呼叫依到達順序一個一個處理（同 MaximumParallelInvocationsPerClient 1）；處理中可以再呼叫對方。

// Frame 是一個訊框
type Frame struct {
	T  string          `json:"t"`
	ID int64           `json:"id,omitempty"`
	M  string          `json:"m,omitempty"`
	D  json.RawMessage `json:"d,omitempty"`
	E  string          `json:"e,omitempty"`
}

// RemoteError 是對方回的錯誤代碼
type RemoteError struct{ Code string }

func (e *RemoteError) Error() string { return "對方回錯誤：" + e.Code }

// ErrorCode 取出錯誤代碼（不是 RemoteError 回空字串）
func ErrorCode(err error) string {
	var re *RemoteError
	if errors.As(err, &re) {
		return re.Code
	}
	return ""
}

// CodeError 讓處理者回指定的錯誤代碼
type CodeError string

func (e CodeError) Error() string { return string(e) }

// Handler 處理對方的呼叫（回傳值序列化成 ret 的 d）與單向訊息（method 以 call 與否區分）
type Handler interface {
	HandleCall(ctx context.Context, method string, data json.RawMessage) (any, error)
	HandleMsg(ctx context.Context, method string, data json.RawMessage)
}

// Peer 是一條連線的一端
type Peer struct {
	conn    *websocket.Conn
	handler Handler

	mu      sync.Mutex
	next    int64
	pending map[int64]chan Frame
	closed  bool
	err     error
	done    chan struct{}

	// WriteTimeout：單則送不出去多久就放棄並關掉連線（慢用戶端）
	WriteTimeout time.Duration
}

// NewPeer 包一條已建立的 WebSocket
func NewPeer(conn *websocket.Conn, h Handler) *Peer {
	return &Peer{conn: conn, handler: h, pending: map[int64]chan Frame{}, done: make(chan struct{}), WriteTimeout: 15 * time.Second}
}

// Done 在連線結束時關閉
func (p *Peer) Done() <-chan struct{} { return p.done }

// Err 是連線結束的原因
func (p *Peer) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

func (p *Peer) write(ctx context.Context, f Frame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	wctx, cancel := context.WithTimeout(ctx, p.WriteTimeout)
	defer cancel()
	if err := p.conn.Write(wctx, websocket.MessageText, b); err != nil {
		p.fail(err)
		return err
	}
	return nil
}

// Call 呼叫對方的方法，等回應（ctx 取消或連線斷了回錯誤）
func (p *Peer) Call(ctx context.Context, method string, req, resp any) error {
	d, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ch := make(chan Frame, 1)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return errors.New("連線已結束")
	}
	p.next++
	id := p.next
	p.pending[id] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
	}()
	if err := p.write(ctx, Frame{T: "call", ID: id, M: method, D: d}); err != nil {
		return err
	}
	select {
	case f := <-ch:
		if f.E != "" {
			return &RemoteError{Code: f.E}
		}
		if resp != nil && len(f.D) > 0 {
			return json.Unmarshal(f.D, resp)
		}
		return nil
	case <-p.done:
		return errors.New("連線已結束")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Send 送單向訊息
func (p *Peer) Send(ctx context.Context, method string, data any) error {
	d, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return p.write(ctx, Frame{T: "msg", M: method, D: d})
}

// SendRaw 送已經序列化好的單向訊息
func (p *Peer) SendRaw(ctx context.Context, method string, d json.RawMessage) error {
	return p.write(ctx, Frame{T: "msg", M: method, D: d})
}

func (p *Peer) fail(err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	p.closed = true
	p.err = err
	close(p.done)
}

// Close 以狀態碼與原因關掉連線
func (p *Peer) Close(code websocket.StatusCode, reason string) {
	_ = p.conn.Close(code, reason)
	p.fail(fmt.Errorf("關閉：%s", reason))
}

// Run 讀到連線結束為止（呼叫依序交給一個工作 goroutine 處理）；回傳結束的原因
func (p *Peer) Run(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	calls := make(chan Frame, 256)
	go func() {
		for {
			select {
			case f := <-calls:
				p.serve(ctx, f)
			case <-p.done:
				return
			}
		}
	}()
	for {
		_, data, err := p.conn.Read(ctx)
		if err != nil {
			p.fail(err)
			return err
		}
		var f Frame
		if json.Unmarshal(data, &f) != nil {
			p.Close(websocket.StatusPolicyViolation, "invalid")
			return errors.New("訊框不是 JSON")
		}
		switch f.T {
		case "ret":
			p.mu.Lock()
			ch := p.pending[f.ID]
			p.mu.Unlock()
			if ch != nil {
				ch <- f
			}
		case "call":
			select {
			case calls <- f:
			default:
				p.Close(websocket.StatusPolicyViolation, "rate_limited")
				return errors.New("呼叫堆積太多")
			}
		case "msg":
			if p.handler != nil {
				p.handler.HandleMsg(ctx, f.M, f.D)
			}
		default:
			p.Close(websocket.StatusPolicyViolation, "invalid")
			return errors.New("不認得的訊框")
		}
	}
}

func (p *Peer) serve(ctx context.Context, f Frame) {
	var out Frame
	out.T, out.ID = "ret", f.ID
	if p.handler == nil {
		out.E = "invalid"
	} else {
		resp, err := p.handler.HandleCall(ctx, f.M, f.D)
		switch {
		case err != nil:
			var ce CodeError
			if errors.As(err, &ce) {
				out.E = string(ce)
			} else {
				out.E = "error"
			}
		default:
			if resp != nil {
				b, merr := json.Marshal(resp)
				if merr != nil {
					out.E = "error"
				} else {
					out.D = b
				}
			}
		}
	}
	_ = p.write(ctx, out)
}
