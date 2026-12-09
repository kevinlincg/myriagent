package hubserver

import "testing"

func TestHealthProbeAddr(t *testing.T) {
	for listen, want := range map[string]string{
		":443":              "127.0.0.1:443",
		":8443":             "127.0.0.1:8443",
		"0.0.0.0:8443":      "127.0.0.1:8443",
		"[::]:8443":         "127.0.0.1:8443",
		"172.18.0.1:8443":   "172.18.0.1:8443",
		"127.0.0.1:9000":    "127.0.0.1:9000",
		"[2001:db8::1]:443": "[2001:db8::1]:443",
		"":                  "127.0.0.1:443",
	} {
		if got := healthProbeAddr(listen); got != want {
			t.Errorf("listen=%q：得到 %q，要 %q", listen, got, want)
		}
	}
}
