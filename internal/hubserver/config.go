package hubserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// Config 是 hub 的設定：<資料夾>/hub.json，命令列的選項優先
type Config struct {
	DataDir       string `json:"-"`
	Domain        string `json:"domain"`        // 對外的網域（hub.example.com）；acme 模式必填
	PublicOrigin  string `json:"publicOrigin"`  // 對外的網址（預設 https://網域，非 443 埠時帶埠號）；信封的 aud、配對網址都用它
	Listen        string `json:"listen"`        // 聽哪裡（預設 :443）
	HTTPRedirect  string `json:"httpRedirect"`  // 選用：在這裡（例如 :80）把 http 轉到 https
	TLSMode       string `json:"tls"`           // acme｜self｜files
	ACMEEmail     string `json:"acmeEmail"`     // Let's Encrypt 的聯絡信箱（選用）
	ACMEDirectory string `json:"acmeDirectory"` // 選用：ACME 目錄網址（測試用的 staging）
	CertFile      string `json:"certFile"`      // files 模式
	KeyFile       string `json:"keyFile"`
	DrainSeconds  int    `json:"drainSeconds"` // 部署時的排空最多多久（秒，預設 30）
	// TrustedProxies：放在反向代理（nginx 等）後面時，代理的位址（IP 或 CIDR）。只有來自這些位址的連線，
	// 才採信 X-Forwarded-For 當用戶端位址（登入退避、配對限流、稽核都看它）；代理要自己覆寫這個標頭。預設空＝不信任。
	TrustedProxies []string `json:"trustedProxies"`
	// PeerControl：允許電腦對電腦的遠端操作（PeerCmd，sync-protocol 14.7）。安全決定：預設關閉；關閉時 PeerCmd 一律回 disabled。
	// 各台電腦自己的遠端政策（Off／View／Control）在開啟之後照舊有效。
	PeerControl bool `json:"peerControl"`

	Version string `json:"-"`
	Build   string `json:"-"`
}

// DefaultDataDir：Linux /var/lib/myriagent-hub、macOS /Library/Application Support/MyriagentHub
func DefaultDataDir() string {
	if env := os.Getenv("MYRIAGENT_HUB_DATA"); env != "" {
		return env
	}
	if runtime.GOOS == "darwin" {
		return "/Library/Application Support/MyriagentHub"
	}
	return "/var/lib/myriagent-hub"
}

func configPath(data string) string { return filepath.Join(data, "hub.json") }

// loadConfig 讀 hub.json（沒有就是預設值）
func loadConfig(data string) (*Config, error) {
	cfg := &Config{DataDir: data}
	b, err := os.ReadFile(configPath(data))
	if err == nil {
		if err := json.Unmarshal(b, cfg); err != nil {
			return nil, fmt.Errorf("hub.json 格式錯誤：%w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	cfg.DataDir = data
	return cfg, nil
}

func saveConfig(cfg *Config) error {
	b, _ := json.MarshalIndent(cfg, "", "  ")
	return writeFileAtomic(configPath(cfg.DataDir), append(b, '\n'), 0o600)
}

// finish 補上預設值並檢查
func (c *Config) finish() error {
	if c.Listen == "" {
		c.Listen = ":443"
	}
	if c.TLSMode == "" {
		if c.Domain != "" && net.ParseIP(c.Domain) == nil && c.Domain != "localhost" {
			c.TLSMode = "acme"
		} else {
			c.TLSMode = "self"
		}
	}
	if c.DrainSeconds <= 0 {
		c.DrainSeconds = 30
	}
	if c.PublicOrigin == "" {
		host := c.Domain
		if host == "" {
			host = "localhost"
		}
		_, port, _ := net.SplitHostPort(c.Listen)
		origin := "https://" + host
		if port != "" && port != "443" {
			origin += ":" + port
		}
		c.PublicOrigin = origin
	}
	o, err := syncproto.NormalizeOrigin(c.PublicOrigin)
	if err != nil {
		return fmt.Errorf("對外網址不合格：%w", err)
	}
	c.PublicOrigin = o
	if c.TLSMode == "files" && (c.CertFile == "" || c.KeyFile == "") {
		return errors.New("files 模式要設定 certFile 與 keyFile")
	}
	if _, err := parseTrustedProxies(c.TrustedProxies); err != nil {
		return err
	}
	return nil
}
