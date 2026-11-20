package hubserver

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
)

var errAlreadyRunning = errors.New("這個資料夾已經有一個 hub 在跑")

const usage = `用法：myriagent hub <子指令> [選項]

子指令：
  serve      執行伺服器（預設）
  init       寫設定檔 <資料夾>/hub.json（安裝腳本用）
  admin      主控台：status、reset-owner、backup-now、restore、drain、undrain、rotate-hub-identity、preflight、health、devices

共同選項：
  --data DIR   資料夾（預設 Linux /var/lib/myriagent-hub、macOS /Library/Application Support/MyriagentHub；或 MYRIAGENT_HUB_DATA）
`

// Main 是 myriagent hub
func Main(args []string, version, build string) error {
	cmd := "serve"
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		cmd, args = args[0], args[1:]
	}
	switch cmd {
	case "serve":
		return serveMain(args, version, build)
	case "init":
		return initMain(args)
	case "admin":
		return AdminMain(args, version, build, os.Stdout)
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	}
	return fmt.Errorf("不認得的子指令 %q\n\n%s", cmd, usage)
}

func configFlags(fs *flag.FlagSet) (data *string, apply func(*Config)) {
	data = fs.String("data", DefaultDataDir(), "資料夾")
	domain := fs.String("domain", "", "對外的網域（hub.example.com）")
	origin := fs.String("public-origin", "", "對外的網址（預設 https://網域）")
	listen := fs.String("listen", "", "聽哪裡（預設 :443）")
	tlsMode := fs.String("tls", "", "acme（Let's Encrypt，TLS-ALPN-01）｜self（自簽，測試用）｜files（自備憑證）")
	email := fs.String("email", "", "Let's Encrypt 的聯絡信箱")
	acmeDir := fs.String("acme-directory", "", "ACME 目錄網址（測試用的 staging）")
	cert := fs.String("cert", "", "files 模式的憑證（PEM）")
	key := fs.String("key", "", "files 模式的私鑰（PEM）")
	redirect := fs.String("http-redirect", "", "把這個位址（例如 :80）的 http 轉到 https")
	apply = func(c *Config) {
		set := func(dst *string, v string) {
			if v != "" {
				*dst = v
			}
		}
		set(&c.Domain, *domain)
		set(&c.PublicOrigin, *origin)
		set(&c.Listen, *listen)
		set(&c.TLSMode, *tlsMode)
		set(&c.ACMEEmail, *email)
		set(&c.ACMEDirectory, *acmeDir)
		set(&c.CertFile, *cert)
		set(&c.KeyFile, *key)
		set(&c.HTTPRedirect, *redirect)
	}
	return data, apply
}

func serveMain(args []string, version, build string) error {
	fs := flag.NewFlagSet("hub serve", flag.ContinueOnError)
	data, apply := configFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, _ := filepath.Abs(*data)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if lf, err := os.OpenFile(filepath.Join(dir, "hub.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
		log.SetOutput(io.MultiWriter(os.Stderr, lf))
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	apply(cfg)
	cfg.Version, cfg.Build = version, build
	lock, err := acquireLock(dir)
	if err != nil {
		return err
	}
	defer func() {
		if lock != nil {
			_ = lock.Close()
		}
	}()
	s, err := New(cfg)
	if err != nil {
		return err
	}
	defer s.Close()
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if s.defaultPassword() {
		log.Printf("擁有者 admin 的密碼還是預設值（changeme2026）：請馬上到 %s 登入並改密碼，改之前不能使用網頁版與核准配對", cfg.PublicOrigin)
	}
	return s.Serve(ctx)
}

func initMain(args []string) error {
	fs := flag.NewFlagSet("hub init", flag.ContinueOnError)
	data, apply := configFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, _ := filepath.Abs(*data)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	apply(cfg)
	check := *cfg
	if err := check.finish(); err != nil {
		return err
	}
	if err := saveConfig(cfg); err != nil {
		return err
	}
	fmt.Printf("已寫入 %s（對外 %s，TLS %s，聽 %s）\n", configPath(dir), check.PublicOrigin, check.TLSMode, check.Listen)
	return nil
}
