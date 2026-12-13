package agent

import (
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 遠端指令（docs/sync-protocol.md 14.4、14.6）：伺服器只是第一道，電腦是最後一道。依序：
//   1. 信封（syncproto.VerifyEnvelope（這條連線接受 issuer.kind = browser 與 device，後者是 peer1）：版本、大小、釘選的伺服器身分簽章、嚴格解析、aud／dev／conn、cid、tier、伺服器時間、issuer、target）
//   2. 去重（同一個 cid 至多執行一次；內容不同回 conflict）
//   3. 型錄的路由與形狀（5a、5b）
//   4. 對話是這台的（5c，not_owner）
//   5. 層級由這台以自己的事實重算、與信封取較高（5d）
//   6. 本機政策（5e：Off／View 一律拒絕，Control 才收；完全自動要另外允許）——只能在這台的設定頁改
//   7. 卡片摘要（5h：approve／answer／approvePlan 的 rd1 要等於目前的卡片，否則 stale）
//   8. 交給中樞（以一個不登記的「回應檢視」執行，輸出照白名單回給伺服器）
// 每一筆（含被拒的）都寫進 sync/remote-audit.log。

type syncSeen struct {
	Digest  string `json:"digest"`
	State   string `json:"state"`
	Code    string `json:"code,omitempty"`
	Message string `json:"message,omitempty"`
	At      int64  `json:"at"`
}

type syncRemote struct {
	s    *syncer
	exec sync.Mutex // 指令依序執行
	mu   sync.Mutex
	seen map[string]syncSeen
}

func (r *syncRemote) init(s *syncer) {
	r.s = s
	r.seen = map[string]syncSeen{}
}

func (r *syncRemote) seenFile() string { return filepath.Join(syncDir(r.s.root), "commands-seen.json") }

func (r *syncRemote) loadSeen() {
	b, err := os.ReadFile(r.seenFile())
	if err != nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	_ = json.Unmarshal(b, &r.seen)
	if r.seen == nil {
		r.seen = map[string]syncSeen{}
	}
	for cid, e := range r.seen {
		if e.State == "executing" {
			// 執行中當機：不重做，回 unknown
			e.State = "unknown"
			r.seen[cid] = e
		}
	}
}

// remember 記下去重的結果（保留 8 天）
func (r *syncRemote) remember(cid string, e syncSeen) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen[cid] = e
	cut := time.Now().Add(-8 * 24 * time.Hour).UnixMilli()
	for k, v := range r.seen {
		if v.At < cut {
			delete(r.seen, k)
		}
	}
	writeJSON(r.seenFile(), r.seen)
}

func (r *syncRemote) audit(entry map[string]any) {
	entry["at"] = time.Now().UnixMilli()
	b, _ := json.Marshal(entry)
	_ = os.MkdirAll(syncDir(r.s.root), 0o700)
	f, err := os.OpenFile(filepath.Join(syncDir(r.s.root), "remote-audit.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(b, '\n'))
	_ = f.Close()
}

// handle 處理一則 Command（在自己的 goroutine）：結果與輸出以同一條連線送回
func (r *syncRemote) handle(conn *syncConn, data json.RawMessage) {
	var d syncproto.CommandDelivery
	if json.Unmarshal(data, &d) != nil || !syncproto.IsULID(d.CommandID) {
		return
	}
	r.exec.Lock()
	res, outputs := r.execute(conn, &d)
	r.exec.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, o := range outputs {
		_ = conn.peer.Call(ctx, syncproto.MCommandOutput, syncproto.CommandOutput{CommandID: d.CommandID, Message: o}, nil)
	}
	if err := conn.peer.Call(ctx, syncproto.MCommandResult, res, nil); err != nil {
		log.Printf("同步：送不出遠端指令的結果：%v", err)
	}
}

func rejected(cid, code, msg string) syncproto.CommandResult {
	return syncproto.CommandResult{CommandID: cid, State: "rejected", Code: code, Message: msg}
}

func (r *syncRemote) execute(conn *syncConn, d *syncproto.CommandDelivery) (syncproto.CommandResult, []json.RawMessage) {
	s := r.s
	h := s.h
	s.mu.Lock()
	if s.cfg == nil {
		s.mu.Unlock()
		return rejected(d.CommandID, syncproto.CodeBusy, ""), nil
	}
	cfg := *s.cfg
	s.mu.Unlock()
	hub, err := syncproto.ParseSPKI(cfg.HubSpki)
	if err != nil {
		return rejected(d.CommandID, syncproto.CodeInvalid, ""), nil
	}
	lower, upper, ok := conn.clock.Bounds(time.Now())
	v := syncproto.VerifyEnvelope(&d.Envelope, d.CommandID, hub, syncproto.EnvelopeTarget{Aud: cfg.Server, Dev: cfg.DeviceID, Conn: conn.nonceS, AcceptsDeviceKind: conn.features[syncproto.FeaturePeer]}, lower, upper, ok)
	entry := map[string]any{"cid": d.CommandID}
	if !v.OK() {
		entry["step"], entry["code"], entry["detail"] = v.Step, v.Code, v.Detail
		r.audit(entry)
		return rejected(d.CommandID, v.Code, ""), nil
	}
	body := v.Body
	entry["issuer"], entry["issuerKind"] = body.Issuer.Label, body.Issuer.Kind // kind 是 browser 或 device（另一台電腦經 PeerCmd，peer1）
	var cmd map[string]any
	_ = json.Unmarshal(body.Cmd, &cmd)
	name, _ := cmd["cmd"].(string)
	entry["cmd"] = name
	// 去重：同一個 cid 同樣的內容回上一次的結果，不同內容拒絕
	r.mu.Lock()
	prev, seen := r.seen[d.CommandID]
	r.mu.Unlock()
	if seen {
		if prev.Digest != v.Digest {
			entry["step"], entry["code"] = "seen", syncproto.CodeConflict
			r.audit(entry)
			return rejected(d.CommandID, syncproto.CodeConflict, ""), nil
		}
		return syncproto.CommandResult{CommandID: d.CommandID, State: prev.State, Code: prev.Code, Message: prev.Message}, nil
	}
	reject := func(step, code, msg string) (syncproto.CommandResult, []json.RawMessage) {
		entry["step"], entry["code"] = step, code
		r.audit(entry)
		return rejected(d.CommandID, code, msg), nil
	}
	spec, known := syncproto.LookupCommand(name)
	if !known {
		return reject("route", syncproto.CodeInvalid, "")
	}
	if err := syncproto.CheckShape(cmd); err != nil {
		return reject("shape", syncproto.CodeInvalid, "")
	}

	// 5c～5h：在中樞的鎖底下看這台的事實
	rx := remoteExecs[name]
	h.mu.Lock()
	var c *Conv
	facts := syncproto.TierFacts{}
	if spec.Route == syncproto.RouteOwner {
		conv, _ := cmd["conversationId"].(string)
		for _, x := range h.convs {
			if !x.Meta.IsDraft && syncproto.ServerConversationID(cfg.DeviceID, x.Meta.ID) == conv {
				c = x
				break
			}
		}
		if c == nil {
			h.mu.Unlock()
			return reject("conversation", syncproto.CodeNotOwner, "這台沒有這個對話")
		}
		mode := c.Meta.Permission
		facts.Mode = &mode
		if name == "setOption" && cmd["key"] == "permission" {
			t, _ := cmd["value"].(string)
			if t == "" || t == "default" {
				t = h.conversationDefault(c.Meta.Provider).Permission
			}
			facts.TargetMode = &t
		}
	} else if rx != nil {
		if rx.facts != nil {
			facts = rx.facts(h, cmd)
		}
	} else if acct, _ := cmd["accountId"].(string); h.account(acct) == nil {
		h.mu.Unlock()
		return reject("conversation", syncproto.CodeInvalid, "這台沒有這個帳戶")
	}
	if name == "conversationCreate" {
		t, _ := cmd["permissionMode"].(string)
		facts.TargetMode = &t
	}
	if p, ok := cmd["path"].(string); ok && name == "setFolder" {
		known := syncKnownFolder(h, p)
		facts.FolderSafe = &known
	}
	if p, ok := cmd["folder"].(string); ok && p != "" {
		known := syncKnownFolder(h, p)
		facts.FolderSafe = &known
	}
	tier := syncproto.EvaluateTier(cmd, facts, false).Max(syncproto.Tier{Level: body.Tier, FullAccess: body.FullAccess})
	entry["tier"] = tier.Level
	s.mu.Lock()
	local := s.localLocked()
	s.mu.Unlock()
	level := local.RemoteControlLevel
	if local.RemotePaused {
		level = "Off"
	}
	policyAllowed := syncproto.PolicyAllows(level, local.AllowRemoteFullAccess, tier)
	if handled, allowed := ivyRemotePolicy(h.root, name, body.Issuer.Kind, local, tier); handled {
		policyAllowed = allowed
	}
	if !policyAllowed {
		h.mu.Unlock()
		message := "這台的設定不允許遠端操作（在這台的設定頁「多電腦同步」允許）"
		if name == "ivyRead" || name == "ivyAction" {
			message = "這台尚未允許 Ivy 存取或管理，或同步／遠端操作已暫停；請檢查 iMac 的 Ivy 整合設定"
		}
		res, out := reject("policy", syncproto.CodePolicy, message)
		lvl := tier.Level
		res.Tier = &lvl
		return res, out
	}
	switch name {
	case "approve", "approvePlan", "answer", "skipQuestion":
		itemID, _ := cmd["itemId"].(string)
		it := c.item(itemID)
		digest, _ := cmd["requestDigest"].(string)
		if it == nil || c.pending[itemID] == nil || (name != "skipQuestion" || digest != "") && !syncproto.DigestMatches(syncItemDigest(it), digest) {
			h.mu.Unlock()
			return reject("card", syncproto.CodeStale, "這張卡片已在其他地方處理或內容變了")
		}
		if name == "approve" && cmd["choice"] == "allowSession" && !it.CanAllowForSession {
			h.mu.Unlock()
			return reject("card", syncproto.CodeInvalid, "")
		}
	}
	h.mu.Unlock()

	r.remember(d.CommandID, syncSeen{Digest: v.Digest, State: "executing", At: time.Now().UnixMilli()})
	view := &View{id: -1, out: make(chan []byte, 512), mode: "remote", open: map[string]bool{}, visible: map[string]bool{}}
	res := syncproto.CommandResult{CommandID: d.CommandID, State: "done"}
	if rx != nil {
		if code, msg := rx.run(r, d.CommandID, cmd, view); code != "" {
			res = rejected(d.CommandID, code, msg)
		}
	} else if name == "conversationCreate" {
		if code, msg := r.create(d.CommandID, cmd, view); code != "" {
			res = rejected(d.CommandID, code, msg)
		}
	} else {
		msg := map[string]any{}
		for k, x := range cmd {
			msg[k] = x
		}
		msg["conversationId"] = c.Meta.ID
		if name == "setAccount" {
			msg["accountId"] = cmd["accountId"]
		}
		h.handle(view, msg)
	}
	lvl := tier.Level
	res.Tier = &lvl
	entry["state"], entry["code"] = res.State, res.Code
	r.audit(entry)
	r.remember(d.CommandID, syncSeen{Digest: v.Digest, State: res.State, Code: res.Code, Message: res.Message, At: time.Now().UnixMilli()})
	if local.NotifyRemoteActions && tier.Level >= 1 && res.State == "done" {
		h.mu.Lock()
		h.broadcast(map[string]any{"type": "toast", "level": "info", "text": "遠端操作（" + body.Issuer.Label + "）：" + name})
		h.mu.Unlock()
	}
	// 回應檢視收到的訊息：照白名單回給伺服器（本機 id 由伺服器換成它的 id）
	var outputs []json.RawMessage
	for {
		select {
		case b := <-view.out:
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				if t, _ := m["type"].(string); syncproto.OutputAllowed(name, t) {
					outputs = append(outputs, b)
				}
			}
			continue
		default:
		}
		break
	}
	return res, outputs
}

// syncKnownFolder：本機使用者選過的資料夾（最近資料夾）
func syncKnownFolder(h *Hub, p string) bool {
	for _, f := range h.settings.RecentFolders {
		if f == p {
			return true
		}
	}
	return false
}

// create：伺服器草稿第一次送出時建立的新對話（id 由 cid 推得；已存在回 conflict，什麼都不建）
func (r *syncRemote) create(cid string, cmd map[string]any, view *View) (string, string) {
	h := r.s.h
	local, ok := syncproto.LocalIDForCreated(cid)
	if !ok {
		return syncproto.CodeInvalid, ""
	}
	str := func(k string) string { s, _ := cmd[k].(string); return s }
	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	if h.convs[local] != nil {
		return syncproto.CodeConflict, "新對話的 id 已存在"
	}
	if _, err := os.Stat(h.convDir(local)); err == nil {
		return syncproto.CodeConflict, "新對話的 id 已存在"
	}
	a := h.account(str("accountId"))
	if a == nil {
		return syncproto.CodeInvalid, "這台沒有這個帳戶"
	}
	perm := str("permissionMode")
	okMode := false
	for _, m := range permissionModes(a.Provider) {
		if m.Value == perm {
			okMode = true
		}
	}
	if !okMode {
		return syncproto.CodeInvalid, "這種代理沒有這個權限模式"
	}
	folder := str("folder")
	if folder != "" {
		if fi, err := os.Stat(folder); err != nil || !fi.IsDir() {
			return syncproto.CodeConflict, "找不到這個資料夾：" + folder
		}
	}
	model := str("model")
	if model == "" {
		model = "default"
		if d := h.conversationDefault(a.Provider); d.Model != nil {
			model = *d.Model
		} else if m := h.settings.LastModel[a.ID]; m != "" {
			model = m
		}
	}
	c := &Conv{Meta: ConvMeta{ID: local, AccountID: a.ID, Provider: a.Provider, Title: "新對話", Model: model, Effort: orDefault(str("effort"), "default"),
		Permission: perm, CreatedAt: nowMs(), UpdatedAt: nowMs(), IsDraft: true}}
	if folder != "" {
		c.Meta.CustomFolder, c.Meta.WorkingDirectory = true, folder
	}
	c.init()
	h.convs[local] = c
	if text := str("text"); text != "" {
		h.send(view, c, text)
	}
	c.Meta.IsDraft = false
	if t := str("title"); t != "" {
		c.Meta.Title = truncateRunes(t, 80)
	}
	c.changed()
	c.save(h)
	h.pushConversations()
	return "", ""
}
