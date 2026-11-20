package hubserver

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/crypto/acme"
	"golang.org/x/crypto/acme/autocert"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// TLS 的三種模式：
//   - acme：Let's Encrypt，以 TLS-ALPN-01 在 443 埠取得與更新憑證（不需要 80 埠；憑證快取在 <資料夾>/acme）
//   - self：自簽憑證（本機測試、內網）；電腦配對時要另外信任這張憑證（MYRIAGENT_HUB_CA）或明確允許不驗證
//   - files：自己準備的憑證與私鑰（PEM）
// 不論哪一種，伺服器都記下每條連線實際送出的葉憑證 SPKI：裝置通道的 Hello 以它比對 observedSpkiSha256（第 3 節）。

// spkiTracker 記下每條 TLS 連線送出的葉憑證 SPKI 雜湊（以底層的 net.Conn 為鍵）
type spkiTracker struct {
	mu sync.Mutex
	m  map[net.Conn]string
}

func newSpkiTracker() *spkiTracker { return &spkiTracker{m: map[net.Conn]string{}} }

func (t *spkiTracker) record(c net.Conn, cert *tls.Certificate) {
	if c == nil || cert == nil {
		return
	}
	leaf := cert.Leaf
	if leaf == nil && len(cert.Certificate) > 0 {
		leaf, _ = x509.ParseCertificate(cert.Certificate[0])
	}
	if leaf == nil {
		return
	}
	t.mu.Lock()
	t.m[c] = syncproto.SpkiSHA256(leaf.RawSubjectPublicKeyInfo)
	t.mu.Unlock()
}

func (t *spkiTracker) get(c net.Conn) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.m[c]
}

func (t *spkiTracker) forget(c net.Conn) {
	t.mu.Lock()
	delete(t.m, c)
	t.mu.Unlock()
}

// wrap 包住 GetCertificate：送出哪張憑證就記下哪張
func (t *spkiTracker) wrap(get func(*tls.ClientHelloInfo) (*tls.Certificate, error)) func(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		cert, err := get(hello)
		if err == nil {
			t.record(hello.Conn, cert)
		}
		return cert, err
	}
}

type connKey struct{}

// connContext 把底層連線放進請求的 context（處理者以它查這條連線的 SPKI）
func connContext(ctx context.Context, c net.Conn) context.Context {
	if tc, ok := c.(*tls.Conn); ok {
		return context.WithValue(ctx, connKey{}, tc.NetConn())
	}
	return context.WithValue(ctx, connKey{}, c)
}

func requestConn(r *http.Request) net.Conn {
	c, _ := r.Context().Value(connKey{}).(net.Conn)
	return c
}

// tlsSetup 依設定建 tls.Config（acme 模式另回 autocert.Manager）
func tlsSetup(cfg *Config, tracker *spkiTracker) (*tls.Config, *autocert.Manager, error) {
	// 不用工作階段票證：續用的連線不會再走 GetCertificate，就記不到這條連線的憑證（裝置的 Hello 要比對）
	base := &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}, SessionTicketsDisabled: true}
	switch cfg.TLSMode {
	case "acme":
		if cfg.Domain == "" {
			return nil, nil, errors.New("acme 模式要設定網域（--domain）")
		}
		m := &autocert.Manager{
			Prompt:     autocert.AcceptTOS,
			HostPolicy: autocert.HostWhitelist(cfg.Domain),
			Cache:      autocert.DirCache(filepath.Join(cfg.DataDir, "acme")),
			Email:      cfg.ACMEEmail,
		}
		if cfg.ACMEDirectory != "" {
			m.Client = &acme.Client{DirectoryURL: cfg.ACMEDirectory}
		}
		base.GetCertificate = tracker.wrap(m.GetCertificate)
		base.NextProtos = []string{"http/1.1", acme.ALPNProto}
		return base, m, nil
	case "self":
		cert, err := selfSignedCert(cfg)
		if err != nil {
			return nil, nil, err
		}
		base.GetCertificate = tracker.wrap(func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return cert, nil })
		return base, nil, nil
	case "files":
		h := &fileCert{cert: cfg.CertFile, key: cfg.KeyFile}
		if _, err := h.get(nil); err != nil {
			return nil, nil, err
		}
		base.GetCertificate = tracker.wrap(h.get)
		return base, nil, nil
	}
	return nil, nil, fmt.Errorf("不認得的 TLS 模式 %q（acme、self、files）", cfg.TLSMode)
}

// fileCert 讀 PEM 憑證；檔案換了（例如外部的 certbot 更新）就重讀
type fileCert struct {
	mu        sync.Mutex
	cert, key string
	mtime     time.Time
	cur       *tls.Certificate
}

func (f *fileCert) get(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, err := os.Stat(f.cert)
	if err != nil {
		if f.cur != nil {
			return f.cur, nil
		}
		return nil, err
	}
	if f.cur == nil || st.ModTime() != f.mtime {
		c, err := tls.LoadX509KeyPair(f.cert, f.key)
		if err != nil {
			if f.cur != nil {
				return f.cur, nil
			}
			return nil, err
		}
		f.cur, f.mtime = &c, st.ModTime()
	}
	return f.cur, nil
}

// selfSignedCert：<資料夾>/tls/self.pem 與 self.key（沒有就產生，十年；名稱含網域、localhost、127.0.0.1、::1）
func selfSignedCert(cfg *Config) (*tls.Certificate, error) {
	dir := filepath.Join(cfg.DataDir, "tls")
	certFile, keyFile := filepath.Join(dir, "self.pem"), filepath.Join(dir, "self.key")
	if c, err := tls.LoadX509KeyPair(certFile, keyFile); err == nil {
		return &c, nil
	}
	certPEM, keyPEM, err := newSelfSigned(cfg.Domain)
	if err != nil {
		return nil, err
	}
	if err := writeFileAtomic(keyFile, keyPEM, 0o600); err != nil {
		return nil, err
	}
	if err := writeFileAtomic(certFile, certPEM, 0o644); err != nil {
		return nil, err
	}
	c, err := tls.X509KeyPair(certPEM, keyPEM)
	return &c, err
}

func newSelfSigned(domain string) (certPEM, keyPEM []byte, err error) {
	priv, err := syncproto.GenerateKey()
	if err != nil {
		return nil, nil, err
	}
	serial, _ := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 120))
	names := []string{"localhost"}
	if domain != "" && net.ParseIP(domain) == nil {
		names = append([]string{domain}, names...)
	}
	ips := []net.IP{net.ParseIP("127.0.0.1"), net.ParseIP("::1")}
	if ip := net.ParseIP(domain); ip != nil {
		ips = append(ips, ip)
	}
	cn := "Myriagent Hub"
	if domain != "" {
		cn = domain
	}
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: cn, Organization: []string{"Myriagent Hub（自簽）"}},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().AddDate(10, 0, 0),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              names,
		IPAddresses:           ips,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		return nil, nil, err
	}
	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		return nil, nil, err
	}
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return certPEM, keyPEM, nil
}

