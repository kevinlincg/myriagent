package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

type statsNegotiationHub struct{ calls atomic.Int32 }

func (h *statsNegotiationHub) HandleCall(_ context.Context, method string, _ json.RawMessage) (any, error) {
	if method == syncproto.MStatsPublish {
		h.calls.Add(1)
	}
	return nil, syncproto.CodeError("invalid")
}
func (*statsNegotiationHub) HandleMsg(context.Context, string, json.RawMessage) {}

// 舊 hub 未協商 stat1 時不送即時狀態，但名冊的 self 與斷線清理仍要保留。
func TestStatsRequiresNegotiatedFeature(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	h.monitor().sample = fakeSample(11)
	h.mu.Unlock()
	remote := &statsNegotiationHub{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		peer := syncproto.NewPeer(ws, remote)
		defer peer.Close(websocket.StatusNormalClosure, "")
		_ = peer.Run(ctx)
	}))
	defer server.Close()
	ws, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	peer := syncproto.NewPeer(ws, &statsNegotiationHub{})
	defer peer.Close(websocket.StatusNormalClosure, "")
	go peer.Run(ctx)
	s := &syncer{h: h, cfg: &syncConfig{}}
	conn := &syncConn{peer: peer, deviceID: "test-device"}
	done := make(chan struct{})
	go func() { defer close(done); s.statsLoop(ctx, conn) }()
	time.Sleep(100 * time.Millisecond)
	statsKick(h)
	time.Sleep(100 * time.Millisecond)
	if n := remote.calls.Load(); n != 0 {
		t.Errorf("未協商 stat1 卻送出 %d 次 StatsPublish", n)
	}
	st := statsOf(h)
	st.mu.Lock()
	self := st.selfID
	st.mu.Unlock()
	if self != conn.deviceID {
		t.Errorf("未支援即時狀態仍須保留名冊的 self：%q", self)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("停止連線後狀態迴圈未結束")
	}
}

func TestStatsUpdateRequiresNegotiatedFeature(t *testing.T) {
	h, _ := newTestHub(t)
	s := &syncer{h: h}
	raw, _ := json.Marshal(syncproto.StatsUpdate{Devices: []syncproto.DeviceStatsEntry{}})
	for _, enabled := range []bool{false, true} {
		conn := &syncConn{features: map[string]bool{syncproto.FeatureStat1: enabled}}
		syncMsgHandlers[syncproto.MStatsUpdate](s, conn, raw)
		want := int64(0)
		if enabled {
			want = 1
		}
		if got := statsReceived(h); got != want {
			t.Fatalf("stat1=%v，收到份數=%d，預期=%d", enabled, got, want)
		}
	}
}
