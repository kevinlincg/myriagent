package hubserver

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 主控台（在 hub 主機上執行，權限就是資料夾的檔案權限）：
//   status               設定、伺服器身分指紋（16 字；電腦要本機確認新身分時與這裡比對）、服務在不在跑、擁有者密碼、裝置
//   reset-owner          擁有者 admin 的密碼改回預設、撤銷所有瀏覽器工作階段（忘記密碼時用）
//   backup-now [--out]   一致的資料庫快照（服務在跑時由服務做）
//   restore FILE         以備份取代 hub.db（服務要先停；原本的改名留著）
//   drain [--seconds N]  排空：不收新連線、請電腦晚點再連（部署前用）；undrain 結束
//   rotate-hub-identity  換伺服器身分金鑰（附輪換聲明，電腦重連時自動改釘）
//   preflight            新版程式上線前的檢查（不改任何東西：設定、身分金鑰、資料庫版本、憑證）
//   health [--url] [--expect-build B]  打本機的 /healthz（部署的健康檢查）
//   devices              列出裝置名冊

// AdminMain 執行一個主控台指令
func AdminMain(args []string, version, build string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New("要指定主控台指令：status、reset-owner、backup-now、restore、drain、undrain、rotate-hub-identity、preflight、health、devices")
	}
	cmd, args := args[0], args[1:]
	fs := flag.NewFlagSet("hub admin "+cmd, flag.ContinueOnError)
	data := fs.String("data", DefaultDataDir(), "資料夾")
	outFile := fs.String("out", "", "backup-now：寫到哪裡")
	seconds := fs.Int("seconds", 0, "drain：排空多久（秒）")
	wait := fs.Duration("wait", 30*time.Second, "等服務回覆多久")
	url := fs.String("url", "", "health：要打的網址（預設依設定打本機）")
	expect := fs.String("expect-build", "", "health：build 要是這個才算健康")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, _ := filepath.Abs(*data)
	running := serviceRunning(dir)
	switch cmd {
	case "status":
		return adminStatus(dir, running, out)
	case "devices":
		return adminDevices(dir, out)
	case "reset-owner", "owner-reset":
		if running {
			return inboxCall(dir, inboxRequest{Op: "reset-owner"}, *wait, out)
		}
		st, err := openStore(filepath.Join(dir, "hub.db"))
		if err != nil {
			return err
		}
		defer st.close()
		if err := resetOwner(st); err != nil {
			return err
		}
		fmt.Fprintln(out, "擁有者密碼已改回預設（changeme2026），所有瀏覽器已登出；啟動服務後請馬上登入改密碼")
		return nil
	case "backup-now", "backup":
		path := *outFile
		if path != "" {
			path, _ = filepath.Abs(path)
		}
		if running {
			return inboxCall(dir, inboxRequest{Op: "backup", Path: path}, 5*time.Minute, out)
		}
		if path == "" {
			path = filepath.Join(dir, "backups", "hub-"+time.Now().Format("20060102-150405")+".db")
		}
		st, err := openStore(filepath.Join(dir, "hub.db"))
		if err != nil {
			return err
		}
		defer st.close()
		if err := st.backupTo(context.Background(), path); err != nil {
			return err
		}
		fmt.Fprintln(out, path)
		return nil
	case "restore":
		if fs.NArg() != 1 {
			return errors.New("用法：myriagent hub admin restore <備份檔>")
		}
		if running {
			return errors.New("服務正在跑：請先停止服務再還原（systemctl stop myriagent-hub／launchctl bootout system/tw.kevinlincg.myriagent-hub）")
		}
		return adminRestore(dir, fs.Arg(0), out)
	case "drain":
		if !running {
			return errors.New("服務沒有在跑，不需要排空")
		}
		return inboxCall(dir, inboxRequest{Op: "drain", Seconds: *seconds}, *wait, out)
	case "undrain":
		if !running {
			return errors.New("服務沒有在跑")
		}
		return inboxCall(dir, inboxRequest{Op: "undrain"}, *wait, out)
	case "rotate-hub-identity":
		if running {
			return inboxCall(dir, inboxRequest{Op: "rotate-identity"}, *wait, out)
		}
		oldFP, newFP, err := rotateIdentity(dir)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "伺服器身分已輪換：%s → %s\n", oldFP, newFP)
		return nil
	case "preflight":
		return adminPreflight(dir, version, out)
	case "health":
		return adminHealth(dir, *url, *expect, out)
	}
	return fmt.Errorf("不認得的主控台指令 %q", cmd)
}

// inboxCall 把請求放進收件匣，等服務回覆
func inboxCall(dir string, req inboxRequest, wait time.Duration, out io.Writer) error {
	req.At = time.Now().UnixMilli()
	box := inboxDir(dir)
	if err := os.MkdirAll(box, 0o700); err != nil {
		return err
	}
	name := fmt.Sprintf("%d-%s", time.Now().UnixNano(), req.Op)
	b, _ := json.Marshal(req)
	if err := writeFileAtomic(filepath.Join(box, name+".json"), b, 0o600); err != nil {
		return err
	}
	done := filepath.Join(box, name+".done.json")
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		if rb, err := os.ReadFile(done); err == nil {
			_ = os.Remove(done)
			var r inboxReply
			if json.Unmarshal(rb, &r) != nil {
				return errors.New("服務的回覆格式錯誤")
			}
			if !r.OK {
				return errors.New(r.Message)
			}
			fmt.Fprintln(out, r.Message)
			return nil
		}
		time.Sleep(200 * time.Millisecond)
	}
	// 收回請求：服務沒拿走的請求留著，換版後的新服務會照做
	_ = os.Remove(filepath.Join(box, name+".json"))
	return errors.New("等不到服務的回覆（服務卡住了？）")
}

func adminStatus(dir string, running bool, out io.Writer) error {
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	check := *cfg
	cfgErr := check.finish()
	fmt.Fprintf(out, "資料夾：%s\n", dir)
	if cfgErr != nil {
		fmt.Fprintf(out, "設定：有問題（%v）\n", cfgErr)
	} else {
		fmt.Fprintf(out, "對外網址：%s\n聽：%s\nTLS：%s\n", check.PublicOrigin, check.Listen, check.TLSMode)
	}
	if running {
		fmt.Fprintln(out, "服務：執行中")
	} else {
		fmt.Fprintln(out, "服務：沒有在跑")
	}
	if id, err := loadIdentity(dir, false); err == nil {
		fmt.Fprintf(out, "伺服器身分指紋：%s\n（電腦要求本機確認新的伺服器身分時，與這個比對；不要拿網頁上顯示的比）\n", id.Fingerprint())
	} else {
		fmt.Fprintln(out, "伺服器身分：還沒建立（第一次啟動時產生）")
	}
	if exp := certExpiry(&check); !exp.IsZero() {
		fmt.Fprintf(out, "憑證到期：%s\n", exp.Format("2006-01-02 15:04"))
	}
	if _, err := os.Stat(filepath.Join(dir, "hub.db")); err != nil {
		return nil
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "hub.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	var def int
	if db.QueryRow(`SELECT default_pw FROM owner WHERE id=1`).Scan(&def) == nil {
		if def != 0 {
			fmt.Fprintln(out, "擁有者密碼：還是預設值（changeme2026）——請馬上登入改密碼")
		} else {
			fmt.Fprintln(out, "擁有者密碼：已改過")
		}
	}
	var n, revoked int
	_ = db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(revoked_at>0),0) FROM devices WHERE removed=0`).Scan(&n, &revoked)
	var convs int
	_ = db.QueryRow(`SELECT COUNT(*) FROM conversations`).Scan(&convs)
	fmt.Fprintf(out, "裝置：%d 台（已撤銷 %d）\n對話：%d 個\n", n, revoked, convs)
	return nil
}

func adminDevices(dir string, out io.Writer) error {
	db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "hub.db")+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.Query(`SELECT id, name, pubkey, COALESCE(app_version,''), last_seen_at, revoked_at FROM devices WHERE removed=0 ORDER BY created_at`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, pub, ver string
		var seen, rev int64
		if err := rows.Scan(&id, &name, &pub, &ver, &seen, &rev); err != nil {
			return err
		}
		state := "最後上線 " + fmtTime(seen)
		if rev > 0 {
			state = "已撤銷 " + fmtTime(rev)
		}
		fmt.Fprintf(out, "%s  %-20s  指紋 %s  版本 %s  %s\n", id, name, syncproto.Fingerprint(pub), ver, state)
	}
	return rows.Err()
}

func fmtTime(ms int64) string {
	if ms <= 0 {
		return "—"
	}
	return time.UnixMilli(ms).Format("2006-01-02 15:04")
}

func certExpiry(cfg *Config) time.Time {
	var file string
	switch cfg.TLSMode {
	case "self":
		file = filepath.Join(cfg.DataDir, "tls", "self.pem")
	case "files":
		file = cfg.CertFile
	case "acme":
		file = filepath.Join(cfg.DataDir, "acme", cfg.Domain)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return time.Time{}
	}
	for {
		var blk *pem.Block
		blk, b = pem.Decode(b)
		if blk == nil {
			return time.Time{}
		}
		if blk.Type == "CERTIFICATE" {
			if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
				return c.NotAfter
			}
		}
	}
}

func adminRestore(dir, src string, out io.Writer) error {
	src, _ = filepath.Abs(src)
	db, err := sql.Open("sqlite", "file:"+src+"?mode=ro")
	if err != nil {
		return err
	}
	var v string
	err = db.QueryRow(`SELECT value FROM kv WHERE key='schema'`).Scan(&v)
	_ = db.Close()
	if err != nil {
		return fmt.Errorf("%s 不是 hub 的資料庫備份：%w", src, err)
	}
	if n, _ := strconv.Atoi(v); n > schemaVersion {
		return fmt.Errorf("備份的結構版本 %d 比這一版的程式新", n)
	}
	cur := filepath.Join(dir, "hub.db")
	stamp := time.Now().Format("20060102-150405")
	if _, err := os.Stat(cur); err == nil {
		if err := os.Rename(cur, cur+".pre-restore-"+stamp); err != nil {
			return err
		}
	}
	_ = os.Remove(cur + "-wal")
	_ = os.Remove(cur + "-shm")
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := writeFileAtomic(cur, b, 0o600); err != nil {
		return err
	}
	fmt.Fprintf(out, "已還原 %s（原本的資料庫留在 hub.db.pre-restore-%s）。電腦重連時會重新上傳伺服器上不一樣的對話\n", src, stamp)
	return nil
}

// adminPreflight：新版程式在舊版還在跑時做的檢查，不改任何東西
func adminPreflight(dir, version string, out io.Writer) error {
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	if err := cfg.finish(); err != nil {
		return err
	}
	if _, err := loadIdentity(dir, false); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("伺服器身分金鑰讀不了：%w", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "hub.db")); err == nil {
		db, err := sql.Open("sqlite", "file:"+filepath.Join(dir, "hub.db")+"?mode=ro&_pragma=busy_timeout(5000)")
		if err != nil {
			return err
		}
		var v string
		err = db.QueryRow(`SELECT value FROM kv WHERE key='schema'`).Scan(&v)
		_ = db.Close()
		if err != nil {
			return fmt.Errorf("資料庫讀不了：%w", err)
		}
		if n, _ := strconv.Atoi(v); n > schemaVersion {
			return fmt.Errorf("資料庫的結構版本 %d 比這一版（%s）新：不能降版", n, version)
		}
	}
	switch cfg.TLSMode {
	case "files":
		if _, err := tls.LoadX509KeyPair(cfg.CertFile, cfg.KeyFile); err != nil {
			return fmt.Errorf("憑證讀不了：%w", err)
		}
	case "acme":
		if err := os.MkdirAll(filepath.Join(dir, "acme"), 0o700); err != nil {
			return fmt.Errorf("acme 快取資料夾不能寫：%w", err)
		}
	}
	fmt.Fprintf(out, "preflight 通過（%s，對外 %s）\n", version, cfg.PublicOrigin)
	return nil
}

// adminHealth：打本機的 /healthz（以設定的網域當 SNI、不驗憑證：只確定這台的服務回應了，不是安全判斷）
func adminHealth(dir, url, expect string, out io.Writer) error {
	cfg, err := loadConfig(dir)
	if err != nil {
		return err
	}
	if err := cfg.finish(); err != nil {
		return err
	}
	host := strings.TrimPrefix(cfg.PublicOrigin, "https://")
	if url == "" {
		url = "https://" + healthProbeAddr(cfg.Listen) + "/healthz"
	}
	sni, _, err := net.SplitHostPort(host)
	if err != nil {
		sni = host
	}
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{ServerName: sni, InsecureSkipVerify: true}}}
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Host = host
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("連不上 %s：%w", url, err)
	}
	defer resp.Body.Close()
	var h struct {
		OK       bool   `json:"ok"`
		Build    string `json:"build"`
		Version  string `json:"version"`
		Draining bool   `json:"draining"`
	}
	if resp.StatusCode != 200 || json.NewDecoder(resp.Body).Decode(&h) != nil || !h.OK {
		return fmt.Errorf("健康檢查失敗（HTTP %d）", resp.StatusCode)
	}
	if expect != "" && h.Build != expect {
		return fmt.Errorf("執行中的 build 是 %s，不是 %s", h.Build, expect)
	}
	fmt.Fprintf(out, "健康：版本 %s（build %s）%s\n", h.Version, h.Build, map[bool]string{true: "，排空中", false: ""}[h.Draining])
	return nil
}

// healthProbeAddr：健康檢查要連的位址。聽全部介面（:443、0.0.0.0、::）就連本機；
// 只聽某個位址（例如放在 nginx 後面時的 docker 橋接位址）就連那個位址，連 127.0.0.1 會被拒絕。
func healthProbeAddr(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil || port == "" {
		port = "443"
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}
