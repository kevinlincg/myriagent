package agent

import (
	"context"
	"encoding/json"
	"sort"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 上傳（Go 版自己的對帳，取代 C# 的 outbox／PublishBatch）：
//   - 連上之後先送整份對話清單與帳戶狀態，再問伺服器每個對話的摘要（Manifest），內容不同的整份重送（第一段 reset）。
//   - 之後中樞每次把變更送給網頁（flushHooks）時，同一批項目、標頭、輸入區排進待送，連線的 goroutine 依序送出（每次等回應）。
//   - 清單與帳戶每秒比對一次，變了才送（刪除、改名、帳戶狀態）。
// 伺服器原樣保存每筆項目的 JSON，兩邊以同一套雜湊（syncproto.ConvDigest）判斷一不一樣，所以斷線期間的變更重連後一定補得齊。

const (
	syncMaxItemBytes  = 256 << 10
	syncChunkItems    = 300
	syncChunkBytes    = 6 << 20
	syncTruncateBytes = 64 << 10
)

type syncPendingConv struct {
	items    map[string]json.RawMessage
	header   json.RawMessage
	composer json.RawMessage
}

type syncPublisher struct {
	mu        sync.Mutex
	online    bool
	convs     map[string]*syncPendingConv
	order     []string
	published map[string]bool
	listHash  string
	stateHash string
	stateDirt bool
	listDirt  bool
	kick      chan struct{}
}

func (p *syncPublisher) init() {
	p.convs = map[string]*syncPendingConv{}
	p.published = map[string]bool{}
	p.kick = make(chan struct{}, 1)
}

func (p *syncPublisher) wake() {
	select {
	case p.kick <- struct{}{}:
	default:
	}
}

func (p *syncPublisher) pendingCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.convs)
}

func (p *syncPublisher) markState() {
	p.mu.Lock()
	p.stateDirt = true
	p.mu.Unlock()
	p.wake()
}

func init() {
	registerFlushHook(func(h *Hub, c *Conv, items []*Item, header, composer bool) {
		s := syncerOf(h)
		if s == nil || c.Meta.IsDraft || c.Meta.Ephemeral {
			return
		}
		send, metaOnly := syncPublishPolicy(h, c)
		if !send {
			return
		}
		if metaOnly {
			items = nil
		}
		p := &s.pub
		p.mu.Lock()
		online := p.online
		p.mu.Unlock()
		if !online {
			return
		}
		var hb, cb json.RawMessage
		if header || composer {
			hb, cb = syncWireMeta(h, c)
		}
		wire := make(map[string]json.RawMessage, len(items))
		for _, it := range items {
			wire[it.ID] = syncWireItemFor(s, c, it)
		}
		p.mu.Lock()
		pc := p.convs[c.Meta.ID]
		if pc == nil {
			pc = &syncPendingConv{items: map[string]json.RawMessage{}}
			p.convs[c.Meta.ID] = pc
			p.order = append(p.order, c.Meta.ID)
		}
		for id, w := range wire {
			pc.items[id] = w
		}
		if hb != nil {
			pc.header, pc.composer = hb, cb
		}
		if !p.published[c.Meta.ID] {
			p.listDirt = true
		}
		p.mu.Unlock()
		p.wake()
	})
}

// syncWireMeta：上傳的標頭（拿掉只在這台有意義的最近資料夾與指令清單）與輸入區（持有 h.mu）
func syncWireMeta(h *Hub, c *Conv) (json.RawMessage, json.RawMessage) {
	hd := h.header(c)
	hd.RecentFolders = nil
	hd.Commands = nil
	hb, _ := json.Marshal(hd)
	cb, _ := json.Marshal(c.composer())
	return hb, cb
}

// syncWireItem：上傳的項目＝網頁的 Item，去掉只在宿主的欄位（原文、工具 id、CLI 請求 id），等待中的卡片加上摘要 rd1；
// 太大的長欄位只留尾段（伺服器單筆上限）。以 map 序列化：鍵排序固定，同樣的內容一定是同樣的位元組（對帳的雜湊靠它）
func syncWireItem(it *Item) json.RawMessage { return syncWireItemFor(nil, nil, it) }

// syncWireItemFor 同 syncWireItem，並套用 registerWireItemHook 登記的改寫（s、c 可為 nil）
func syncWireItemFor(s *syncer, c *Conv, it *Item) json.RawMessage {
	b, _ := json.Marshal(it)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	delete(m, "text")
	delete(m, "toolUseId")
	delete(m, "requestId")
	if d := syncItemDigest(it); d != "" {
		m["requestDigest"] = d
	}
	for _, f := range wireItemHooks {
		f(s, c, m)
	}
	out, _ := json.Marshal(m)
	if len(out) <= syncMaxItemBytes {
		return out
	}
	for _, k := range []string{"output", "detail", "html", "detailHtml"} {
		if s, ok := m[k].(string); ok && len(s) > syncTruncateBytes {
			r := []rune(s)
			for len(string(r)) > syncTruncateBytes {
				r = r[len(r)/4:]
			}
			m[k] = "…（前面已截斷）" + string(r)
		}
	}
	delete(m, "diff")
	out, _ = json.Marshal(m)
	if len(out) <= syncMaxItemBytes {
		return out
	}
	out, _ = json.Marshal(map[string]any{"id": it.ID, "kind": it.Kind, "status": it.Status, "time": it.Time, "seq": it.Seq,
		"html": "<p>（這一筆太大，沒有同步到伺服器）</p>"})
	return out
}

// syncItemDigest：等待中的卡片的 rd1 摘要（RequestKey 是 CLI 的請求 id，只在這台）
func syncItemDigest(it *Item) string {
	if it.Status != "Waiting" || it.RequestID == "" || (it.Kind != "Approval" && it.Kind != "Question" && it.Kind != "PlanApproval") {
		return ""
	}
	in := syncproto.DigestInput{Kind: it.Kind, ToolName: it.ToolName, ToolKind: it.ToolKind, Title: it.Title, Text: it.Text, Detail: it.Detail,
		FilePath: it.FilePath, CanAllowForSession: it.CanAllowForSession, AllowSessionLabel: it.AllowSessionLabel, RequestKey: it.RequestID}
	if it.Diff != nil {
		in.Diff = []syncproto.DigestDiffLine{}
		for _, d := range it.Diff {
			in.Diff = append(in.Diff, syncproto.DigestDiffLine{T: d.T, S: d.S})
		}
	}
	if it.Questions != nil {
		in.Questions = []syncproto.DigestQuestion{}
		for _, q := range it.Questions {
			dq := syncproto.DigestQuestion{ID: q.ID, Header: q.Header, Text: q.Text, Multi: q.Multi, AllowOther: q.AllowOther, Secret: q.Secret,
				Options: []syncproto.DigestOption{}}
			for _, o := range q.Options {
				dq.Options = append(dq.Options, syncproto.DigestOption{Label: o.Label, Description: o.Description, Preview: o.Preview})
			}
			in.Questions = append(in.Questions, dq)
		}
	}
	return syncproto.RequestDigest(in)
}

// syncSummaries：整份對話清單（持有 h.mu）
func syncSummaries(h *Hub) []syncproto.ConvSummary {
	out := []syncproto.ConvSummary{}
	for _, c := range h.convs {
		if c.Meta.IsDraft || c.Meta.Ephemeral {
			continue
		}
		if send, _ := syncPublishPolicy(h, c); !send {
			continue
		}
		wd := ""
		if c.Meta.CustomFolder {
			wd = c.Meta.WorkingDirectory
		}
		out = append(out, syncproto.ConvSummary{ID: c.Meta.ID, AccountID: c.Meta.AccountID, Provider: c.Meta.Provider, Title: c.Meta.Title,
			UpdatedAt: c.Meta.UpdatedAt, WorkingDirectory: wd, CustomFolder: c.Meta.CustomFolder, Running: c.running, Waiting: c.waiting()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *syncer) callCtx(ctx context.Context, conn *syncConn, method string, req, resp any) error {
	cctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return conn.peer.Call(cctx, method, req, resp)
}

func (s *syncer) sendList(ctx context.Context, conn *syncConn, force bool) error {
	s.h.mu.Lock()
	list := syncSummaries(s.h)
	s.h.mu.Unlock()
	b, _ := json.Marshal(list)
	hash := syncproto.HashBytes(b)
	p := &s.pub
	p.mu.Lock()
	same := hash == p.listHash && !force && !p.listDirt
	p.listDirt = false
	p.mu.Unlock()
	if same {
		return nil
	}
	if err := s.callCtx(ctx, conn, syncproto.MConversations, syncproto.ConversationsPublish{Items: list}, nil); err != nil {
		return err
	}
	p.mu.Lock()
	p.listHash = hash
	p.published = map[string]bool{}
	for _, c := range list {
		p.published[c.ID] = true
	}
	p.mu.Unlock()
	return nil
}

func (s *syncer) sendState(ctx context.Context, conn *syncConn, force bool) error {
	s.h.mu.Lock()
	views := s.h.baseAccountViews()
	cli := s.h.cliViews()
	s.h.mu.Unlock()
	st := syncproto.DeviceState{Accounts: []json.RawMessage{}, Cli: map[string]json.RawMessage{}}
	for _, v := range views {
		b, _ := json.Marshal(v)
		st.Accounts = append(st.Accounts, b)
	}
	for k, v := range cli {
		b, _ := json.Marshal(v)
		st.Cli[k] = b
	}
	s.mu.Lock()
	st.Policy = s.policyLocked()
	s.mu.Unlock()
	b, _ := json.Marshal(st)
	hash := syncproto.HashBytes(b)
	p := &s.pub
	p.mu.Lock()
	same := hash == p.stateHash && !force
	p.stateDirt = false
	p.mu.Unlock()
	if same {
		return nil
	}
	if err := s.callCtx(ctx, conn, syncproto.MState, st, nil); err != nil {
		return err
	}
	p.mu.Lock()
	p.stateHash = hash
	p.mu.Unlock()
	return nil
}

// fullConv 算一個對話的摘要；和伺服器的不同就整份重送
func (s *syncer) fullConv(ctx context.Context, conn *syncConn, id, serverDigest string) error {
	s.h.mu.Lock()
	c := s.h.convs[id]
	if c == nil || c.Meta.IsDraft || c.Meta.Ephemeral {
		s.h.mu.Unlock()
		return nil
	}
	send, metaOnly := syncPublishPolicy(s.h, c)
	if !send {
		s.h.mu.Unlock()
		return nil
	}
	hb, cb := syncWireMeta(s.h, c)
	items := make([]*Item, len(c.Items))
	if !metaOnly {
		copy(items, c.Items)
	} else {
		items = items[:0]
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Seq != items[j].Seq {
			return items[i].Seq < items[j].Seq
		}
		return items[i].ID < items[j].ID
	})
	wire := make([]json.RawMessage, len(items))
	refs := make([]syncproto.ItemRef, len(items))
	for i, it := range items {
		wire[i] = syncWireItemFor(s, c, it)
		refs[i] = syncproto.ItemRef{ID: it.ID, Hash: syncproto.HashBytes(wire[i])}
	}
	s.h.mu.Unlock()
	if syncproto.ConvDigest(syncproto.MetaHash(hb, cb), refs) == serverDigest {
		return nil
	}
	first := true
	for first || len(wire) > 0 {
		n, size := 0, 0
		for n < len(wire) && n < syncChunkItems && (n == 0 || size+len(wire[n]) <= syncChunkBytes) {
			size += len(wire[n])
			n++
		}
		msg := syncproto.ConvSync{ConversationID: id, Items: wire[:n]}
		if first {
			msg.Reset, msg.Header, msg.Composer = true, hb, cb
		}
		if err := s.callCtx(ctx, conn, syncproto.MConvSync, msg, nil); err != nil {
			return err
		}
		wire = wire[n:]
		first = false
	}
	return nil
}

// publishLoop：連上之後的上傳，直到連線結束
func (s *syncer) publishLoop(ctx context.Context, conn *syncConn) error {
	p := &s.pub
	p.mu.Lock()
	p.online = true
	p.convs = map[string]*syncPendingConv{}
	p.order = nil
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.online = false
		p.convs = map[string]*syncPendingConv{}
		p.order = nil
		p.mu.Unlock()
	}()
	if err := s.sendList(ctx, conn, true); err != nil {
		return err
	}
	if err := s.sendState(ctx, conn, true); err != nil {
		return err
	}
	for _, f := range syncOnlineHooks {
		if err := f(ctx, s, conn); err != nil {
			return err
		}
	}
	var man syncproto.ManifestResponse
	if err := s.callCtx(ctx, conn, syncproto.MManifest, struct{}{}, &man); err != nil {
		return err
	}
	s.h.mu.Lock()
	ids := make([]string, 0, len(s.h.convs))
	for id, c := range s.h.convs {
		if !c.Meta.IsDraft && !c.Meta.Ephemeral {
			ids = append(ids, id)
		}
	}
	s.h.mu.Unlock()
	for _, id := range ids {
		if err := s.fullConv(ctx, conn, id, man.Conversations[id]); err != nil {
			return err
		}
	}
	s.markSynced()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-conn.peer.Done():
			return conn.peer.Err()
		case <-p.kick:
		case <-tick.C:
		}
		if err := s.sendList(ctx, conn, false); err != nil {
			return err
		}
		if err := s.sendState(ctx, conn, false); err != nil {
			return err
		}
		for {
			p.mu.Lock()
			if len(p.order) == 0 {
				p.mu.Unlock()
				break
			}
			id := p.order[0]
			p.order = p.order[1:]
			pc := p.convs[id]
			delete(p.convs, id)
			p.mu.Unlock()
			if pc == nil {
				continue
			}
			items := make([]json.RawMessage, 0, len(pc.items))
			for _, w := range pc.items {
				items = append(items, w)
			}
			err := s.callCtx(ctx, conn, syncproto.MConvSync, syncproto.ConvSync{ConversationID: id, Header: pc.header, Composer: pc.composer, Items: items}, nil)
			if syncproto.ErrorCode(err) == "unknown_conversation" {
				// 伺服器還不知道這個對話（清單還沒送到）：先送清單再整份補
				if err := s.sendList(ctx, conn, true); err != nil {
					return err
				}
				err = s.fullConv(ctx, conn, id, "")
			}
			if err != nil {
				return err
			}
		}
		s.markSynced()
	}
}

func (s *syncer) markSynced() {
	s.mu.Lock()
	s.lastSync = time.Now().UnixMilli()
	s.mu.Unlock()
}
