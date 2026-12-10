package agent

import (
	"context"
	"encoding/json"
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
	first := <-sent
	for i := 0; i < 10; i++ {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
	second := <-sent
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
