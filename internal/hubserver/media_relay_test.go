package hubserver

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"
)

func TestMediaRefPurposeExpiry(t *testing.T) {
	now := time.Now().UnixMilli()
	for _, tc := range []struct {
		ref, purpose string
		at           int64
		want         bool
	}{{"list", "media", now, true}, {"list", "file", now, false}, {"file", "file", now, true}, {"file", "media", now, false}, {"file", "file", now - (15 * time.Minute).Milliseconds(), false}, {"list", "thumb", now - (30 * 24 * time.Hour).Milliseconds(), false}, {"item:x", "media", 0, true}, {"item:x", "file", now, false}, {"unknown", "media", now, false}} {
		if got := mediaRefAllowed(tc.ref, tc.purpose, tc.at, now); got != tc.want {
			t.Fatalf("%+v got %v", tc, got)
		}
	}
}
func TestMediaRelayQueueAndCancel(t *testing.T) {
	// 不使用 acquire 的 peer，直接驗證名額分配：同來源第 21 個排隊，別的來源可先取得總名額。
	p := &relayPool{active: map[string]*relayWait{}, counts: map[*deviceConn]int{}}
	a, b := &deviceConn{}, &deviceConn{}
	p.counts[a] = 20
	one := &relayTicket{conn: a, ready: make(chan struct{})}
	two := &relayTicket{conn: b, ready: make(chan struct{})}
	p.queue = []*relayTicket{one, two}
	p.dispatchSlots()
	if one.granted || !two.granted {
		t.Fatal("來源滿時應排隊，不阻擋別的來源")
	}
	p.release(a, "")
	if !one.granted {
		t.Fatal("名額空出應交給等待者")
	}
	p2 := &relayPool{active: map[string]*relayWait{}, counts: map[*deviceConn]int{a: 20, b: 44}}
	pending := &relayTicket{conn: a, ready: make(chan struct{})}
	p2.queue = []*relayTicket{pending}
	p2.dispatchSlots()
	if pending.granted {
		t.Fatal("合計 64 不能再發")
	}
}

func TestMediaRelayFirstByteTimeout(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	peer, dev, _ := mediaProvenDevice(t, l, owner)
	g := l.Server.gw
	g.mu.Lock()
	g.devices[dev].conn.hello.Features = append(g.devices[dev].conn.hello.Features, "media1")
	g.mu.Unlock()
	old := relayFirstByteWait
	relayFirstByteWait = 30 * time.Millisecond
	defer func() { relayFirstByteWait = old }()
	_, err := l.Server.requestSegment(context.Background(), mediaRefRow{dev: dev, ref: "00000000000000000000000000"}, "media", 0, 0)
	if err != errRelayTimeout {
		t.Fatalf("沒有首位元組要逾時：%v", err)
	}
	p := relaysOf(l.Server)
	p.mu.Lock()
	remaining := len(p.active) + len(p.counts)
	p.mu.Unlock()
	if remaining != 0 {
		t.Fatal("逾時應釋放名額")
	}
	peer.Close(1000, "")
}

func TestMediaRelayHeaderOnlyPutCancelled(t *testing.T) {
	l := startHub(t)
	owner := newClient(t, l)
	owner.loginChanged()
	peer, dev, _ := mediaProvenDevice(t, l, owner)
	token := refreshAccess(t, peer)
	g := l.Server.gw
	g.mu.Lock()
	g.devices[dev].conn.hello.Features = append(g.devices[dev].conn.hello.Features, "media1")
	g.mu.Unlock()
	old := relayFirstByteWait
	relayFirstByteWait = 100 * time.Millisecond
	defer func() { relayFirstByteWait = old }()
	result := make(chan error, 1)
	go func() {
		_, err := l.Server.requestSegment(context.Background(), mediaRefRow{dev: dev, ref: "00000000000000000000000000"}, "media", 0, 0)
		result <- err
	}()
	p := relaysOf(l.Server)
	id := ""
	deadline := time.Now().Add(time.Second)
	for id == "" && time.Now().Before(deadline) {
		p.mu.Lock()
		for key := range p.active {
			id = key
		}
		p.mu.Unlock()
		if id == "" {
			time.Sleep(time.Millisecond)
		}
	}
	if id == "" {
		t.Fatal("轉送沒有開始")
	}
	u, _ := url.Parse(l.Origin)
	transport := owner.http.Transport.(*http.Transport)
	socket, err := tls.Dial("tcp", u.Host, transport.TLSClientConfig.Clone())
	if err != nil {
		t.Fatal(err)
	}
	defer socket.Close()
	_ = socket.SetDeadline(time.Now().Add(2 * time.Second))
	_, err = fmt.Fprintf(socket, "PUT /api/v1/device/relay/%s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\nX-Status: 206\r\nX-Total-Length: 1\r\nContent-Range: bytes 0-0/1\r\nContent-Length: 1\r\n\r\n", id, u.Host, token)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != errRelayTimeout {
		t.Fatalf("沒有首byte必須逾時 %v", err)
	}
	response, err := http.ReadResponse(bufio.NewReader(socket), nil)
	if err != nil {
		t.Fatalf("取消應解除尚未收到本文的PUT handler：%v", err)
	}
	response.Body.Close()
	if response.StatusCode != 400 && response.StatusCode != 410 {
		t.Fatalf("取消的PUT不應成功：%d", response.StatusCode)
	}
	peer.Close(1000, "")
}

func TestMediaListThumbCacheBounded(t *testing.T) {
	defer SetMediaLimitsForTest(1<<20, 0)()
	l := startHub(t)
	old := maxListThumbCacheBytes
	maxListThumbCacheBytes = 8
	defer func() { maxListThumbCacheBytes = old }()
	for i, ref := range []string{"a", "b", "item"} {
		purpose := "list"
		if i == 2 {
			purpose = "item:x"
		}
		_, err := l.st.db.Exec(`INSERT INTO media_refs(device_id,ref,conv_id,item_id,purpose,created_at)VALUES('d',?,'c','i',?,0)`, ref, purpose)
		if err != nil {
			t.Fatal(err)
		}
	}
	l.saveThumb(mediaRefRow{dev: "d", ref: "a"}, []byte("123456"))
	l.saveThumb(mediaRefRow{dev: "d", ref: "item"}, []byte("item-data"))
	l.saveThumb(mediaRefRow{dev: "d", ref: "b"}, []byte("123456"))
	if len(l.cachedThumb(mediaRefRow{dev: "d", ref: "a"})) != 0 || len(l.cachedThumb(mediaRefRow{dev: "d", ref: "b"})) == 0 || len(l.cachedThumb(mediaRefRow{dev: "d", ref: "item"})) == 0 {
		t.Fatal("抽屜快取只淘汰最舊list，不淘汰item正本")
	}
}

func TestMediaMissingLimit(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want int
	}{{"", 200}, {"invalid", 200}, {"-1", 200}, {"0", 1}, {"201", 200}, {"1", 1}} {
		if got := mediaMissingLimit(tc.v); got != tc.want {
			t.Fatalf("limit %q = %d want %d", tc.v, got, tc.want)
		}
	}
}
