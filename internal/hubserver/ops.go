package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 主控台（myriagent hub admin）與執行中的服務之間以「收件匣」溝通（同 C# 的 admin-inbox）：主控台在 <資料夾>/admin-inbox
// 放一個 <名稱>.json 請求，服務每秒處理一次、寫 <名稱>.done.json 回覆；服務沒在跑時主控台自己直接做（能直接做的事）。
// 不開任何網路埠給主控台，權限就是資料夾的檔案權限。

type inboxRequest struct {
	Op      string `json:"op"`
	Seconds int    `json:"seconds,omitempty"`
	Path    string `json:"path,omitempty"`
	At      int64  `json:"at"`
}

type inboxReply struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	At      int64  `json:"at"`
}

func inboxDir(data string) string { return filepath.Join(data, "admin-inbox") }

func (s *Server) processInbox() {
	dir := inboxDir(s.cfg.DataDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	names := []string{}
	for _, e := range entries {
		n := e.Name()
		if strings.HasSuffix(n, ".json") && !strings.HasSuffix(n, ".done.json") && !strings.HasPrefix(n, ".") {
			names = append(names, n)
		}
	}
	sort.Strings(names)
	for _, n := range names {
		file := filepath.Join(dir, n)
		b, err := os.ReadFile(file)
		_ = os.Remove(file)
		if err != nil {
			continue
		}
		var req inboxRequest
		reply := inboxReply{At: time.Now().UnixMilli()}
		switch {
		case json.Unmarshal(b, &req) != nil:
			reply.Message = "請求格式錯誤"
		case req.At > 0 && time.Since(time.UnixMilli(req.At)) > 10*time.Minute:
			reply.Message = "請求已過期（超過 10 分鐘）"
		case req.At > 0 && time.UnixMilli(req.At).Before(s.started.Add(-time.Second)) && req.Op == "drain":
			// 服務啟動之前寫的排空請求（舊版沒處理就換版了）：不理，免得新版一啟動就排空
			reply.Message = "請求早於這次啟動，不處理"
		default:
			reply = s.runInbox(req)
		}
		out, _ := json.Marshal(reply)
		_ = writeFileAtomic(filepath.Join(dir, strings.TrimSuffix(n, ".json")+".done.json"), out, 0o600)
	}
}

func (s *Server) runInbox(req inboxRequest) inboxReply {
	ok := func(msg string) inboxReply { return inboxReply{OK: true, Message: msg, At: time.Now().UnixMilli()} }
	switch req.Op {
	case "drain":
		sec := req.Seconds
		if sec <= 0 {
			sec = s.cfg.DrainSeconds
		}
		s.Drain(time.Duration(sec) * time.Second)
		return ok(fmt.Sprintf("排空中，%d 秒後自動恢復", sec))
	case "undrain":
		s.Drain(0)
		return ok("已恢復接受連線")
	case "backup":
		path := req.Path
		if path == "" {
			path = filepath.Join(s.cfg.DataDir, "backups", "hub-"+time.Now().Format("20060102-150405")+".db")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		if err := s.st.backupTo(ctx, path); err != nil {
			return inboxReply{Message: "備份失敗：" + err.Error()}
		}
		pruneBackups(filepath.Dir(path), 14)
		return ok(path)
	case "reset-owner":
		if err := resetOwner(s.st); err != nil {
			return inboxReply{Message: err.Error()}
		}
		s.gw.sessionsRevokedExcept("")
		s.gw.passwordStateChanged()
		return ok("擁有者密碼已改回預設（changeme2026），所有瀏覽器已登出；請馬上登入改密碼")
	case "rotate-identity":
		oldFP, newFP, err := rotateIdentity(s.cfg.DataDir)
		if err != nil {
			return inboxReply{Message: err.Error()}
		}
		id, err := loadIdentity(s.cfg.DataDir, false)
		if err != nil {
			return inboxReply{Message: err.Error()}
		}
		s.id.mu.Lock()
		s.id.priv, s.id.spki, s.id.rotation = id.priv, id.spki, id.rotation
		s.id.mu.Unlock()
		// 所有電腦重連：Hello 帶輪換聲明，電腦自動改釘新的身分
		s.gw.mu.Lock()
		for _, d := range s.gw.devices {
			if d.conn != nil {
				go d.conn.peer.Close(4000, "identity_rotated")
			}
		}
		s.gw.mu.Unlock()
		return ok(fmt.Sprintf("伺服器身分已輪換：%s → %s", oldFP, newFP))
	}
	return inboxReply{Message: "不認得的請求 " + req.Op}
}

func resetOwner(st *store) error {
	if err := st.setOwner(ownerRow{UserName: OwnerUserName, PwHash: hashPassword(DefaultPassword), DefaultPw: true, ChangedAt: time.Now().UnixMilli()}); err != nil {
		return err
	}
	if _, err := st.revokeAllSessionsExcept(""); err != nil {
		return err
	}
	st.audit("console", "", "owner.reset", OwnerUserName, "ok", nil)
	return nil
}

// pruneBackups：只留最新的 keep 份自動備份
func pruneBackups(dir string, keep int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "hub-") && strings.HasSuffix(e.Name(), ".db") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for len(names) > keep {
		_ = os.Remove(filepath.Join(dir, names[0]))
		names = names[1:]
	}
}
