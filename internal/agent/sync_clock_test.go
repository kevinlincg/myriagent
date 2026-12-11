package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 假 hub 故意不回應發布，驗證校準期限也能取消卡住的網路呼叫。
type clockRenewSilentHub struct{}

func (clockRenewSilentHub) HandleCall(ctx context.Context, _ string, _ json.RawMessage) (any, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (clockRenewSilentHub) HandleMsg(context.Context, string, json.RawMessage) {}

func TestSyncClockRenewalCancelsPublisher(t *testing.T) {
	for _, tc := range []struct {
		name      string
		remaining time.Duration
	}{
		{"已達重連時間", -time.Second},
		{"發布中到達重連時間", 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := newTestHub(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				peer := syncproto.NewPeer(ws, clockRenewSilentHub{})
				defer peer.Close(websocket.StatusNormalClosure, "")
				_ = peer.Run(ctx)
			}))
			defer server.Close()
			ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
			if err != nil {
				t.Fatal(err)
			}
			peer := syncproto.NewPeer(ws, clockRenewSilentHub{})
			defer peer.Close(websocket.StatusNormalClosure, "")
			go peer.Run(ctx)
			s := &syncer{h: h, cfg: &syncConfig{}}
			s.pub.init()
			recv := time.Now().Add(-syncClockRenewAfter + tc.remaining)
			conn := &syncConn{peer: peer, clock: syncproto.ServerClock{ServerTime: 1000, Sent: recv, Received: recv}}
			if _, _, ok := conn.clock.Bounds(time.Now()); !ok {
				t.Fatal("重連必須發生在校準失效之前")
			}
			done := make(chan error, 1)
			go func() { done <- s.publishWithClockRenewal(ctx, conn) }()
			select {
			case err := <-done:
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("到期應結束同步：%v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("到期未結束發布，舊校準會繼續被使用")
			}
			if ctx.Err() != nil {
				t.Fatal("不可取消宿主背景工作")
			}
			s.pub.mu.Lock()
			online := s.pub.online
			s.pub.mu.Unlock()
			if online {
				t.Fatal("結束發布後仍標為在線")
			}
		})
	}
}
