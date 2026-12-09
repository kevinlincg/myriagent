package hubserver

import (
	"net/http"
	"testing"
)

func reqFrom(remote, xff string) *http.Request {
	r, _ := http.NewRequest("GET", "/", nil)
	r.RemoteAddr = remote
	if xff != "" {
		r.Header.Set("X-Forwarded-For", xff)
	}
	return r
}

func TestClientIPTrustedProxy(t *testing.T) {
	nets, err := parseTrustedProxies([]string{"172.18.0.0/16", "10.0.0.5"})
	if err != nil {
		t.Fatal(err)
	}
	trustedProxyNets.Store(&nets)
	t.Cleanup(func() { trustedProxyNets.Store(nil) })

	cases := []struct{ name, remote, xff, want string }{
		{"受信任的代理：採信 X-Forwarded-For", "172.18.0.2:5555", "203.0.113.9", "203.0.113.9"},
		{"代理附加了多個：取最後一個（最靠近代理）", "172.18.0.2:5555", "1.2.3.4, 203.0.113.9", "203.0.113.9"},
		{"單一 IP 也能設", "10.0.0.5:1", "198.51.100.7", "198.51.100.7"},
		{"不受信任的來源：忽略偽造的標頭", "198.51.100.1:5555", "203.0.113.9", "198.51.100.1"},
		{"受信任但標頭不是 IP：退回連線位址", "172.18.0.2:5555", "not-an-ip", "172.18.0.2"},
		{"受信任但沒有標頭：退回連線位址", "172.18.0.2:5555", "", "172.18.0.2"},
	}
	for _, c := range cases {
		if got := clientIP(reqFrom(c.remote, c.xff)); got != c.want {
			t.Errorf("%s：得到 %q，要 %q", c.name, got, c.want)
		}
	}
}

func TestClientIPDefaultsToNoTrust(t *testing.T) {
	trustedProxyNets.Store(nil)
	if got := clientIP(reqFrom("172.18.0.2:5555", "203.0.113.9")); got != "172.18.0.2" {
		t.Fatalf("沒設 trustedProxies 時不能採信標頭：%q", got)
	}
}

func TestParseTrustedProxiesRejectsGarbage(t *testing.T) {
	for _, bad := range []string{"nope", "1.2.3.4/99", "300.1.1.1"} {
		if _, err := parseTrustedProxies([]string{bad}); err == nil {
			t.Errorf("%q 應該被拒絕", bad)
		}
	}
}
