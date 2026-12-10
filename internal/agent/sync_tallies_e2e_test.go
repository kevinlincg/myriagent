package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/schedules"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func TestTallyScheduleSyncEndToEnd(t *testing.T) {
	l, e := hubserver.StartLocal(t.TempDir())
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(l.Close)
	o := newOwner(t, l)
	loginOwner(t, o)
	hA, tvA := newTestHub(t)
	sA := pairAgent(t, l, o, hA, tvA)
	t.Cleanup(sA.stopConnection)
	attachFake(t, hA)
	hB, tvB := newTestHub(t)
	sB := pairAgent(t, l, o, hB, tvB)
	t.Cleanup(sB.stopConnection)
	// 自己有 11，另一台有 23，tok2 只能收到其他台，桌面合計不能再加一次自己。
	now := time.Now()
	setTokens := func(h *Hub, n int64) string {
		h.mu.Lock()
		defer h.mu.Unlock()
		id := h.accounts[0].ID
		tally := h.tally()
		tally.load()
		tally.Days = map[string]map[string]*tokenDay{dayKey(now): {id: {Input: n, Cached: 2, Output: 3}}}
		h.signalTallySync(false)
		return id
	}
	a, b := setTokens(hA, 11), setTokens(hB, 23)
	logicalA, logicalB := syncLogicalIDOf(sA, a), syncLogicalIDOf(sB, b)
	deadline := time.Now().Add(25 * time.Second)
	for {
		hA.mu.Lock()
		rows := append([]syncproto.TokenRow{}, tallyViewOf(hA).tokens...)
		hA.mu.Unlock()
		found := false
		for _, r := range rows {
			if r.LogicalAccountID == logicalB && r.Input == 23 {
				found = true
			}
			if logicalA != logicalB && r.LogicalAccountID == logicalA {
				t.Fatal("tok2 包含自己")
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到其他台 token：%v", rows)
		}
		time.Sleep(50 * time.Millisecond)
	}
	hA.mu.Lock()
	view := hA.tokensView(now)
	entry := view["accounts"].(map[string]any)[a].(map[string]any)
	here := entry["here"].(tokenDay)
	total := entry["today"].(syncproto.TokenCount)
	hA.mu.Unlock()
	want := int64(11)
	if logicalA == logicalB {
		want = 34
	}
	if here.Input != 11 || total.Input != want {
		t.Fatalf("本機與合計錯：here=%v today=%v", here, total)
	}
	browser := o.browser()
	browser.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	init := browser.wait("init", func(m map[string]any) bool { return m["type"] == "init" })
	if init["tokens"].(map[string]any)["scope"] != "all" {
		t.Fatal("瀏覽器 token scope 不合")
	}
	reader, _ := attachFake(t, hB)
	task := job("my.test", "test", nil, 0)
	task.Definition.Actions[0].Arguments = "--password schedule-secret-value"
	reader.set(task)
	tvB.send(map[string]any{"cmd": "scheduleRefresh"})
	waitState(t, hB, "排程掃描完成", func() bool { return hB.sched.scan != nil && hB.sched.store != nil })
	hB.mu.Lock()
	hB.sched.store.State.Adopted = schedules.Toggle(hB.sched.store.State.Adopted, task.Path, true)
	hB.postSchedules(true)
	hB.mu.Unlock()
	tvA.send(map[string]any{"cmd": "scheduleWatch", "on": true}) // A 沒有本機 reader 時仍直接驗下載儲存
	deadline = time.Now().Add(15 * time.Second)
	for {
		hA.mu.Lock()
		remote := append([]syncproto.DeviceSchedules{}, tallyViewOf(hA).schedules...)
		hA.mu.Unlock()
		found := false
		for _, d := range remote {
			if d.DeviceID == sB.cfg.DeviceID {
				raw, _ := json.Marshal(d.Snapshot)
				if strings.Contains(string(raw), "schedule-secret-value") {
					t.Fatal("排程秘密離開了本機")
				}
				entries, _ := d.Snapshot["entries"].([]any)
				found = len(entries) == 1
			}
		}
		if found {
			hA.mu.Lock()
			devices := hA.renderSchedules()["devices"].([]syncproto.DeviceSchedules)
			hA.mu.Unlock()
			if len(devices) == 0 {
				t.Fatal("排程頁沒有其他電腦")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等不到排程摘要：%v", remote)
		}
		time.Sleep(50 * time.Millisecond)
	}
	browser.wait("其他電腦排程", func(m map[string]any) bool {
		sv, _ := m["schedules"].(map[string]any)
		ds, _ := sv["devices"].([]any)
		return m["type"] == "schedules" && len(ds) > 0
	})
	// Off 一定在讀取器執行前拒絕；Control 允許，done 是 reader 操作成功之後才送。
	command := map[string]any{"cmd": "scheduleAction", "deviceId": sB.cfg.DeviceID, "path": task.Path, "action": "run"}
	run := func() map[string]any {
		res, cid := browser.cmd(command)
		if res["accepted"] != true {
			t.Fatalf("hub 拒收：%v", res)
		}
		return browser.wait("排程操作結果", func(m map[string]any) bool { return m["type"] == "commandResult" && m["commandId"] == cid })
	}
	if res := run(); res["code"] != "policy" {
		t.Fatalf("Off 未拒絕：%v", res)
	}
	reader.mu.Lock()
	actions := len(reader.actions)
	reader.mu.Unlock()
	if actions != 0 {
		t.Fatal("被拒的操作還是執行了")
	}
	tvB.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "Control"})
	waitState(t, hB, "政策開啟", func() bool { sB.mu.Lock(); defer sB.mu.Unlock(); return sB.cfg.Local.RemoteControlLevel == "Control" })
	if res := run(); res["state"] != "done" {
		t.Fatalf("Control 未執行：%v", res)
	}
	reader.mu.Lock()
	actions = len(reader.actions)
	reader.mu.Unlock()
	if actions != 1 {
		t.Fatalf("排程應執行一次，實際 %d", actions)
	}
}

func TestRemoteTimedEditKeepsOriginalText(t *testing.T) {
	f := newRemoteFixture(t)
	attachFake(t, f.h)
	cmd := map[string]any{"cmd": "timedSave", "deviceId": f.s.cfg.DeviceID, "conversation": f.conv, "whenKind": "daily", "whenValue": "09:00", "text": strings.Repeat("完整文字", 120)}
	execute := func(cmd map[string]any) syncproto.CommandResult {
		d := f.envelope(f.hub, syncproto.NewULID(time.Now()), cmd, func(b *syncproto.EnvelopeBody) { b.Conv = nil; b.Epoch = nil; b.Tier = 2 })
		res, _ := f.s.rem.execute(f.conn, d)
		return res
	}
	if res := execute(cmd); res.State != "done" {
		t.Fatalf("新增定時訊息：%+v", res)
	}
	f.h.mu.Lock()
	id := f.h.sched.timed[0].ID
	original := f.h.sched.timed[0].Text
	f.h.mu.Unlock()
	f.h.mu.Lock()
	f.h.sched.scan = &schedules.Scan{}
	snapshot := f.h.scheduleSyncSnapshot(f.s)
	wire := snapshot["timed"].([]any)[0].(map[string]any)["conversationId"]
	if wire != f.conv {
		f.h.mu.Unlock()
		t.Fatalf("排程對話必須是同步 id：%v", wire)
	}
	if f.h.renderTimed()[0].(map[string]any)["conversationId"] != f.id {
		f.h.mu.Unlock()
		t.Fatal("上傳不應改掉本機排程 id")
	}
	f.h.mu.Unlock()
	cmd["conversation"] = wire
	cmd["id"] = id
	delete(cmd, "text")
	cmd["whenValue"] = "10:00"
	if res := execute(cmd); res.State != "done" {
		t.Fatalf("編輯定時訊息：%+v", res)
	}
	f.h.mu.Lock()
	got := f.h.sched.timed[0].Text
	f.h.mu.Unlock()
	if got != original {
		t.Fatal("摘要沒改文字時，應保留完整原文")
	}
	for _, action := range []string{"pause", "resume", "delete"} {
		if res := execute(map[string]any{"cmd": "timedAction", "deviceId": f.s.cfg.DeviceID, "id": id, "action": action}); res.State != "done" {
			t.Fatalf("%s：%+v", action, res)
		}
	}
	if res := execute(map[string]any{"cmd": "timedAction", "deviceId": f.s.cfg.DeviceID, "id": id, "action": "run"}); res.Code != syncproto.CodeConflict {
		t.Fatalf("刪除後應 conflict：%+v", res)
	}
}

func TestTallyPublisherCoalescesAndCancels(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	kick := make(chan struct{}, 1)
	sent := make(chan time.Time, 10)
	done := make(chan struct{})
	go func() {
		defer close(done)
		runTallyPublisher(ctx, kick, 40*time.Millisecond, func() (bool, bool) { sent <- time.Now(); return true, true })
	}()
	waitSent := func() time.Time {
		select {
		case at := <-sent:
			return at
		case <-time.After(time.Second):
			t.Fatal("publisher 沒有送出")
			return time.Time{}
		}
	}
	first := waitSent()
	for i := 0; i < 10; i++ {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
	second := waitSent()
	if second.Sub(first) < 35*time.Millisecond {
		t.Fatal("變更未遵守最短上傳間隔")
	}
	select {
	case <-sent:
		t.Fatal("重複通知沒有合併")
	case <-time.After(60 * time.Millisecond):
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("斷線後沒有停掉 publisher")
	}
}

type failedRemoteScheduleReader struct{ *fakeScheduleReader }

func (f failedRemoteScheduleReader) Run(path string) error {
	return fmt.Errorf("測試讀取器失敗")
}

func TestRemoteScheduleReaderFailureAndAgentQueue(t *testing.T) {
	h, tv := newTestHub(t)
	reader, _ := attachFake(t, h)
	task := job("managed.job", "managed", nil, 0)
	reader.set(task)
	tv.send(map[string]any{"cmd": "scheduleRefresh"})
	waitState(t, h, "排程掃描", func() bool { return h.sched.scan != nil && h.sched.store != nil })
	h.mu.Lock()
	h.sched.reader = failedRemoteScheduleReader{reader}
	h.mu.Unlock()
	r := &syncRemote{s: &syncer{h: h}}
	if code, msg := remoteScheduleAction(r, "", map[string]any{"path": task.Path, "action": "run"}, tv.v); code != syncproto.CodeConflict || !strings.Contains(msg, "失敗") {
		t.Fatalf("操作失敗不能回 done：%s %s", code, msg)
	}
	h.mu.Lock()
	busy := h.sched.busy[strings.ToLower(task.Path)]
	h.mu.Unlock()
	if busy {
		t.Fatal("失敗後沒有清除 busy")
	}
	command := map[string]any{"path": task.Path, "task": "explain", "note": "測試補充"}
	if code, msg := remoteScheduleAgent(r, "", command, tv.v); code != "" {
		t.Fatalf("交給代理：%s %s", code, msg)
	}
	h.mu.Lock()
	c := h.managementConversationOf(task.Path)
	if c == nil || c.Meta.IsDraft {
		h.mu.Unlock()
		t.Fatal("遠端應建立正式管理對話並送出")
	}
	c = h.createConversation(h.accounts[0], "排隊測試", "")
	schedules.Put(h.sched.store.State.Links, task.Path, c.Meta.ID)
	c.running = true
	before := len(c.queue)
	h.mu.Unlock()
	if code, msg := remoteScheduleAgent(r, "", command, tv.v); code != "" {
		t.Fatalf("排隊：%s %s", code, msg)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(c.queue) != before+1 || !strings.Contains(c.queue[len(c.queue)-1].Text, "測試補充") {
		t.Fatal("執行中應把完整說明排進佇列")
	}
}

func TestTallyUpdateRejectsOldConnectionAndUnpairStopsDecoration(t *testing.T) {
	h, _ := newTestHub(t)
	s := &syncer{h: h, cfg: &syncConfig{DeviceID: "d_0000000000000000000000000A"}}
	s.pub.init()
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	old := &syncConn{features: map[string]bool{syncproto.FeatureTokensOthers: true, syncproto.FeatureSchedules: true}}
	current := &syncConn{features: old.features}
	s.conn = current
	h.mu.Lock()
	account := h.accounts[0].ID
	tl := h.tally()
	tl.load()
	tl.Days = map[string]map[string]*tokenDay{dayKey(time.Now()): {account: {Input: 11}}}
	h.mu.Unlock()
	logical := syncLogicalIDOf(s, account)
	raw, _ := json.Marshal(syncproto.TokensUpdate{Rows: []syncproto.TokenRow{{LogicalAccountID: logical, Day: dayKey(time.Now()), Input: 17}}})
	syncMsgHandlers[syncproto.MTokensUpdate](s, old, raw)
	h.mu.Lock()
	if len(tallyViewOf(h).tokens) != 0 {
		h.mu.Unlock()
		t.Fatal("舊連線計數不該生效")
	}
	h.mu.Unlock()
	syncMsgHandlers[syncproto.MTokensUpdate](s, current, raw)
	snapshot := map[string]any{"entries": []any{}, "timed": []any{}, "machine": "新連線"}
	sr, _ := json.Marshal(syncproto.SchedulesUpdate{Devices: []syncproto.DeviceSchedules{{DeviceID: "d_0000000000000000000000000B", Snapshot: snapshot}}})
	syncMsgHandlers[syncproto.MSchedulesUpdate](s, current, sr)
	snapshot["machine"] = "舊連線"
	sr, _ = json.Marshal(syncproto.SchedulesUpdate{Devices: []syncproto.DeviceSchedules{{DeviceID: "d_0000000000000000000000000B", Snapshot: snapshot}}})
	syncMsgHandlers[syncproto.MSchedulesUpdate](s, old, sr)
	h.mu.Lock()
	if tallyViewOf(h).schedules[0].Snapshot["machine"] != "新連線" {
		h.mu.Unlock()
		t.Fatal("舊連線蓋掉排程摘要")
	}
	h.mu.Unlock()
	s.mu.Lock()
	s.conn = nil
	s.mu.Unlock()
	h.mu.Lock()
	entry := h.tokensView(time.Now())["accounts"].(map[string]any)[account].(map[string]any)
	if entry["today"].(syncproto.TokenCount).Input != 28 {
		h.mu.Unlock()
		t.Fatal("斷線應保留最後計數下限")
	}
	h.mu.Unlock()
	s.mu.Lock()
	s.cfg = nil
	s.mu.Unlock()
	h.mu.Lock()
	entry = h.tokensView(time.Now())["accounts"].(map[string]any)[account].(map[string]any)
	h.mu.Unlock()
	if entry["here"] != nil || entry["today"].(tokenDay).Input != 11 {
		t.Fatalf("解除配對應只顯示本機：%v", entry)
	}
}

func TestScheduleWireLinksNestedAndUnpublished(t *testing.T) {
	h, _ := newTestHub(t)
	h.mu.Lock()
	defer h.mu.Unlock()
	own := "d_0000000000000000000000000A"
	local := "local-conversation"
	h.convs[local] = &Conv{Meta: ConvMeta{ID: local}}
	h.convs["draft"] = &Conv{Meta: ConvMeta{ID: "draft", IsDraft: true}}
	h.convs["temporary"] = &Conv{Meta: ConvMeta{ID: "temporary"}}
	h.convs["temporary"].Meta.Ephemeral = true
	nested := map[string]any{}
	for _, key := range []string{"provenance", "management", "createdBy", "lastDiagnosis"} {
		nested[key] = map[string]any{"conversationId": local}
	}
	nested["runs"] = []any{map[string]any{"conversationId": local}}
	nested["timed"] = []any{map[string]any{"conversationId": "draft", "conversationExists": true}, map[string]any{"conversationId": "temporary"}, map[string]any{"conversationId": "deleted"}}
	h.scheduleWireLinks(nested, own)
	for _, key := range []string{"provenance", "management", "createdBy", "lastDiagnosis"} {
		if nested[key].(map[string]any)["conversationId"] != syncproto.ServerConversationID(own, local) {
			t.Fatalf("%s 未換成同步 id", key)
		}
	}
	if nested["runs"].([]any)[0].(map[string]any)["conversationId"] != syncproto.ServerConversationID(own, local) {
		t.Fatal("runs 未換成同步 id")
	}
	for _, v := range nested["timed"].([]any) {
		m := v.(map[string]any)
		if m["conversationId"] != nil {
			t.Fatal("草稿、暫存或已刪對話不能產生失效的同步連結")
		}
	}
	if nested["timed"].([]any)[0].(map[string]any)["conversationExists"] != false {
		t.Fatal("未上傳對話不能顯示成可開啟")
	}
}
