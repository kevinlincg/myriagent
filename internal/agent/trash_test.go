package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 對話回收區、同步政策、遠端操作紀錄的測試

const (
	tcA = "c0000000000000a1"
	tcB = "c0000000000000b2"
)

// addStored 在中樞放一個存好的正式對話
func addStored(t *testing.T, h *Hub, id, title string) *Conv {
	t.Helper()
	c := &Conv{Meta: ConvMeta{ID: id, Title: title, AccountID: "x", Provider: "Claude", UpdatedAt: time.Now().UnixMilli()}}
	c.init()
	h.mu.Lock()
	h.convs[id] = c
	c.save(h)
	h.mu.Unlock()
	if _, err := os.Stat(filepath.Join(h.convDir(id), "meta.json")); err != nil {
		t.Fatal(err)
	}
	return c
}

// remoteView 是遠端指令用的檢視（mode=remote）
func remoteView(h *Hub) *View {
	return &View{id: -1, out: make(chan []byte, 512), mode: "remote", open: map[string]bool{}, visible: map[string]bool{}}
}

func (tv *testView) waitType(typ string) map[string]any {
	return tv.wait(typ, func(m map[string]any) bool { return m["type"] == typ })
}

func (tv *testView) mark() int {
	tv.mu.Lock()
	defer tv.mu.Unlock()
	return len(tv.msgs)
}

func (tv *testView) waitAfter(n int, what string, ok func(map[string]any) bool) map[string]any {
	tv.t.Helper()
	for i := 0; i < 500; i++ {
		tv.mu.Lock()
		for _, m := range tv.msgs[n:] {
			if ok(m) {
				tv.mu.Unlock()
				return m
			}
		}
		tv.mu.Unlock()
		time.Sleep(10 * time.Millisecond)
	}
	tv.t.Fatalf("等不到 %s", what)
	return nil
}

func hasConv(h *Hub, id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.convs[id]
	return ok
}

func TestTrashRoundTripWorksUnpaired(t *testing.T) {
	h, tv := newTestHub(t) // 沒有同步器＝沒配對
	addStored(t, h, tcA, "整理報表")
	if err := os.WriteFile(filepath.Join(h.convDir(tcA), "extra.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.handle(remoteView(h), map[string]any{"cmd": "delete", "conversationId": tcA})
	if hasConv(h, tcA) {
		t.Fatal("刪除後對話還在清單")
	}
	if _, err := os.Stat(h.convDir(tcA)); !os.IsNotExist(err) {
		t.Fatal("對話資料夾還留在原處")
	}
	if _, err := os.Stat(filepath.Join(trashDir(h), tcA, "extra.txt")); err != nil {
		t.Fatalf("內容沒有原封不動搬進回收區：%v", err)
	}
	if _, err := os.Stat(filepath.Join(trashDir(h), tcA, serverDeletedFile)); err != nil {
		t.Fatal("搬進去之前要先寫伺服器刪除旁檔")
	}

	n := tv.mark()
	tv.send(map[string]any{"cmd": "syncListTrash"})
	m := tv.waitAfter(n, "trash", func(m map[string]any) bool { return m["type"] == "trash" })
	es, _ := m["entries"].([]any)
	if len(es) != 1 {
		t.Fatalf("回收區清單 %v", m)
	}
	e := es[0].(map[string]any)
	at := int64(e["trashedAt"].(float64))
	if e["conversationId"] != tcA || e["title"] != "整理報表" || e["issuer"] != nil || e["commandId"] != nil ||
		int64(e["expiresAt"].(float64)) != at+30*24*3600*1000 {
		t.Fatalf("清單項目 %v", e)
	}

	n = tv.mark()
	tv.send(map[string]any{"cmd": "syncRestoreTrash", "conversationId": tcA})
	toast := tv.waitAfter(n, "還原提示", func(m map[string]any) bool { return m["type"] == "toast" })
	if toast["text"] != trashRestoredText || toast["level"] != "info" {
		t.Fatalf("提示 %v", toast)
	}
	m = tv.waitAfter(n, "重送回收區", func(m map[string]any) bool { return m["type"] == "trash" })
	if es, _ := m["entries"].([]any); len(es) != 0 {
		t.Fatalf("還原後回收區應該空：%v", m)
	}
	if !hasConv(h, tcA) {
		t.Fatal("還原後對話沒回到清單")
	}
	if _, err := os.Stat(trashInfoPath(h, tcA)); !os.IsNotExist(err) {
		t.Fatal("資訊檔沒拿掉")
	}
	// 還原的對話只在這台：有效政策是 localOnly、不再發布
	if p := policyOf(h).effective(tcA); p != policyLocalOnly {
		t.Fatalf("還原後政策 %q", p)
	}
	h.mu.Lock()
	send, _ := syncPublishPolicy(h, h.convs[tcA])
	h.mu.Unlock()
	if send {
		t.Fatal("還原的對話不該再發布")
	}
}

func TestLocalDeleteStillRemovesFolder(t *testing.T) {
	h, tv := newTestHub(t)
	addStored(t, h, tcA, "本機刪")
	tv.send(map[string]any{"cmd": "delete", "conversationId": tcA})
	if _, err := os.Stat(h.convDir(tcA)); !os.IsNotExist(err) {
		t.Fatal("本機自己刪除要真的刪掉")
	}
	if len(trashOf(h).list(h)) != 0 {
		t.Fatal("本機刪除不進回收區")
	}
}

func TestTrashRestoreConflicts(t *testing.T) {
	h, tv := newTestHub(t)
	addStored(t, h, tcA, "甲")
	h.handle(remoteView(h), map[string]any{"cmd": "delete", "conversationId": tcA})

	fail := func(what string, id any) {
		t.Helper()
		n := tv.mark()
		tv.send(map[string]any{"cmd": "syncRestoreTrash", "conversationId": id})
		m := tv.waitAfter(n, what, func(m map[string]any) bool { return m["type"] == "toast" })
		if m["text"] != trashRestoreFailedText || m["level"] != "error" {
			t.Fatalf("%s：%v", what, m)
		}
		tv.waitAfter(n, what+"重送", func(m map[string]any) bool { return m["type"] == "trash" })
	}
	// 回收區沒有
	fail("回收區沒有", tcB)
	// 清單裡已有同一個 id
	h.mu.Lock()
	h.convs[tcA] = &Conv{Meta: ConvMeta{ID: tcA}}
	h.mu.Unlock()
	fail("清單已有", tcA)
	h.mu.Lock()
	delete(h.convs, tcA)
	h.mu.Unlock()
	// 對話資料夾已存在
	if err := os.MkdirAll(h.convDir(tcA), 0o700); err != nil {
		t.Fatal(err)
	}
	fail("資料夾已存在", tcA)
	if _, err := os.Stat(filepath.Join(trashDir(h), tcA, "meta.json")); err != nil {
		t.Fatal("失敗時不能動回收區裡的資料")
	}
	_ = os.RemoveAll(h.convDir(tcA))
	// 路徑跳脫的 id
	fail("不合格 id", "../conversations/"+tcA)
	// conversationId 不是字串：整個忽略、沒有提示
	n := tv.mark()
	tv.send(map[string]any{"cmd": "syncRestoreTrash", "conversationId": 5})
	tv.send(map[string]any{"cmd": "syncRestoreTrash"})
	time.Sleep(150 * time.Millisecond)
	if tv.mark() != n {
		t.Fatal("conversationId 不是字串要忽略、不回覆")
	}
	// 之後還是能還原
	tv.send(map[string]any{"cmd": "syncRestoreTrash", "conversationId": tcA})
	tv.waitAfter(n, "還原成功", func(m map[string]any) bool { return m["type"] == "toast" && m["level"] == "info" })
}

func TestTrashPurgeRetentionBoundary(t *testing.T) {
	h, _ := newTestHub(t)
	now := int64(1_800_000_000_000)
	old := trashNow
	trashNow = func() int64 { return now }
	t.Cleanup(func() { trashNow = old })
	addStored(t, h, tcA, "甲")
	h.handle(remoteView(h), map[string]any{"cmd": "delete", "conversationId": tcA})
	tr := trashOf(h)
	now += trashRetentionMs // 剛好 30 天還留著
	if n := tr.purge(h); n != 0 || len(tr.list(h)) != 1 {
		t.Fatalf("剛好到期要還在：%d", n)
	}
	now++ // 多 1 毫秒
	if n := tr.purge(h); n != 1 || len(tr.list(h)) != 0 {
		t.Fatalf("過期要清掉：%d", n)
	}
	if _, err := os.Stat(trashInfoPath(h, tcA)); !os.IsNotExist(err) {
		t.Fatal("資訊檔要一起清")
	}
	// 沒有資訊檔的資料夾從現在起算，不會被提早清；不合格名稱不動
	if err := os.MkdirAll(filepath.Join(trashDir(h), tcB), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(trashDir(h), "..bad name"), 0o700); err != nil {
		t.Fatal(err)
	}
	now += 10 * trashRetentionMs
	if n := tr.purge(h); n != 0 {
		t.Fatalf("沒有資訊檔的不能直接清：%d", n)
	}
	if _, ok := readTrashInfo(h, tcB); !ok {
		t.Fatal("沒有資訊檔的資料夾要補寫")
	}
	now += trashRetentionMs + 1
	if n := tr.purge(h); n != 1 {
		t.Fatalf("補寫後過期要清：%d", n)
	}
	if _, err := os.Stat(filepath.Join(trashDir(h), "..bad name")); err != nil {
		t.Fatal("不合格名稱的資料夾不能動")
	}
}

func TestRemoteDeleteNeverDestroysWhenMoveFails(t *testing.T) {
	h, _ := newTestHub(t)
	addStored(t, h, tcA, "甲")
	// 回收區的位置被一般檔案佔住：搬不進去
	if err := os.WriteFile(trashDir(h), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.handle(remoteView(h), map[string]any{"cmd": "delete", "conversationId": tcA})
	if _, err := os.Stat(filepath.Join(h.convDir(tcA), "meta.json")); err != nil {
		t.Fatal("搬不動時不能把對話整個刪掉")
	}
	if _, err := os.Stat(filepath.Join(h.convDir(tcA), serverDeletedFile)); err != nil {
		t.Fatal("搬不動時也要先寫旁檔（不再發布）")
	}
	if hasConv(h, tcA) {
		t.Fatal("對話要從清單拿掉")
	}
}

func TestPendingMoveCompletesAtStart(t *testing.T) {
	h, _ := newTestHub(t)
	addStored(t, h, tcA, "甲")
	if err := os.MkdirAll(trashDir(h), 0o700); err != nil {
		t.Fatal(err)
	}
	trashOf(h).recordPending(h, tcA, trashInfo{TrashedAt: 5, Title: "甲", CommandID: "01J", Issuer: "Chrome・Windows"})
	h.completePendingTrash()
	if hasConv(h, tcA) {
		t.Fatal("補搬時要從清單拿掉")
	}
	es := trashOf(h).list(h)
	if len(es) != 1 || es[0].Info.Title != "甲" || es[0].Info.CommandID != "01J" || es[0].Info.Issuer != "Chrome・Windows" {
		t.Fatalf("補搬後清單 %v", es)
	}
	if len(readPending(h)) != 0 {
		t.Fatal("搬好要從 pending 拿掉")
	}
}

func TestTrashIDRules(t *testing.T) {
	for id, want := range map[string]bool{tcA: true, "c1": true, "": false, "..": false, "a/b": false, `a\b`: false, ".hidden": false, strings.Repeat("a", 65): false} {
		if trashableID(id) != want {
			t.Errorf("%q → %v", id, !want)
		}
	}
}

// ---- 政策 ----

func TestPolicyCommandAndFilter(t *testing.T) {
	h, tv := newTestHub(t)
	ca, cb := addStored(t, h, tcA, "甲"), addStored(t, h, tcB, "乙")
	set := func(id string, p any) {
		tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": id, "policy": p})
	}
	pol := func(c *Conv) (bool, bool) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return syncPublishPolicy(h, c)
	}
	if s, m := pol(ca); !s || m {
		t.Fatalf("預設 full：%v %v", s, m)
	}
	set(tcA, "localOnly")
	if s, m := pol(ca); s || m {
		t.Fatalf("localOnly 不送：%v %v", s, m)
	}
	set(tcB, "metadata")
	if s, m := pol(cb); !s || !m {
		t.Fatalf("metadata 只送中繼資料：%v %v", s, m)
	}
	// 持久化：換一個全新的狀態（模擬重啟）讀得回來
	b, err := os.ReadFile(filepath.Join(h.root, "sync", "policies.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]string
	_ = json.Unmarshal(b, &m)
	if m[tcA] != "localOnly" || m[tcB] != "metadata" {
		t.Fatalf("policies.json %v", m)
	}
	policyStores.Delete(h)
	if s, _ := pol(ca); s {
		t.Fatal("重啟後 localOnly 要還在")
	}
	// 改回 full：不存空值
	set(tcA, "full")
	set(tcB, "full")
	if s, m := pol(ca); !s || m {
		t.Fatalf("改回 full：%v %v", s, m)
	}
	if _, err := os.Stat(filepath.Join(h.root, "sync", "policies.json")); !os.IsNotExist(err) {
		t.Fatal("全部是 full 時不留檔案")
	}
	// 不合格的參數整個忽略（沒有回覆、不改變）
	n := tv.mark()
	for _, p := range []any{"paused", "LOCALONLY", "", 5, nil, "none"} {
		set(tcA, p)
	}
	set("沒有這個對話", "localOnly")
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": 7, "policy": "localOnly"})
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "policy": "localOnly"})
	time.Sleep(100 * time.Millisecond)
	if s, m := pol(ca); !s || m {
		t.Fatalf("不合格的指令改了政策：%v %v", s, m)
	}
	tv.mu.Lock()
	for _, x := range tv.msgs[n:] {
		if x["type"] == "toast" {
			t.Fatalf("不合格的指令不該有提示：%v", x)
		}
	}
	tv.mu.Unlock()
}

func TestPolicyDraftIgnoredAndServerDeletedRefused(t *testing.T) {
	h, tv := newTestHub(t)
	d := tv.newDraft()
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": d, "policy": "localOnly"})
	if p := policyOf(h).effective(d); p != policyFull {
		t.Fatalf("草稿不設政策：%q", p)
	}
	ca := addStored(t, h, tcA, "甲")
	// 已上傳過的對話改 localOnly＝從伺服器刪除：寫旁檔，之後 full／metadata 被拒並跳 toast
	s := &syncer{h: h, root: h.root}
	s.pub.init()
	s.pub.published[tcA] = true
	syncers.Store(h, s)
	t.Cleanup(func() { syncers.Delete(h) })
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": tcA, "policy": "localOnly"})
	if _, err := os.Stat(filepath.Join(h.convDir(tcA), serverDeletedFile)); err != nil {
		t.Fatal("已上傳過的對話改 localOnly 要寫伺服器刪除旁檔")
	}
	for _, p := range []string{"full", "metadata"} {
		n := tv.mark()
		tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": tcA, "policy": p})
		m := tv.waitAfter(n, "被拒的提示", func(m map[string]any) bool { return m["type"] == "toast" })
		if m["text"] != policyServerDeletedText || m["level"] != "error" {
			t.Fatalf("提示 %v", m)
		}
		h.mu.Lock()
		send, _ := syncPublishPolicy(h, ca)
		h.mu.Unlock()
		if send {
			t.Fatal("被拒之後仍不能同步")
		}
	}
	// 沒上傳過的對話改 localOnly 不寫旁檔，之後還能改回
	addStored(t, h, tcB, "乙")
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": tcB, "policy": "localOnly"})
	if _, err := os.Stat(filepath.Join(h.convDir(tcB), serverDeletedFile)); err == nil {
		t.Fatal("沒上傳過不需要旁檔")
	}
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": tcB, "policy": "full"})
	if p := policyOf(h).effective(tcB); p != policyFull {
		t.Fatalf("改回 full：%q", p)
	}
}

func TestPolicyForgottenWhenConversationDeleted(t *testing.T) {
	h, tv := newTestHub(t)
	addStored(t, h, tcA, "甲")
	tv.send(map[string]any{"cmd": "syncSetConversationPolicy", "conversationId": tcA, "policy": "metadata"})
	tv.send(map[string]any{"cmd": "delete", "conversationId": tcA})
	if p := policyOf(h).effective(tcA); p != policyFull {
		t.Fatalf("刪除後政策要清掉：%q", p)
	}
}

func TestPolicyCheckOrder(t *testing.T) {
	cases := []struct {
		req            string
		draft, deleted bool
		ok             bool
	}{
		{"full", false, false, true}, {"metadata", false, false, true}, {"localOnly", false, true, true},
		{"full", false, true, false}, {"metadata", false, true, false}, {"paused", false, false, false},
		{"Full", false, false, false}, {"full", true, false, false}, {"localOnly", true, false, false},
	}
	for _, c := range cases {
		if ok, _ := policyCheck(c.req, c.draft, c.deleted); ok != c.ok {
			t.Errorf("%+v → %v", c, ok)
		}
	}
}
