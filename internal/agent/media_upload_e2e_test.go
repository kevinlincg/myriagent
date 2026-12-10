package agent

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/hubserver"
	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 端到端：瀏覽器上傳（E4）→ addUploaded → 電腦以存取權杖下載（E6）→ 附件出現在輸入區；以上傳 id 移除；
// 伺服器驗不過的上傳不簽；伺服器草稿上附加的檔跟著 conversationCreate 一起送。

func (o *owner) putUpload(id string, data []byte) map[string]any {
	o.t.Helper()
	req, _ := http.NewRequest("PUT", o.origin+"/api/v1/uploads/"+id, bytes.NewReader(data))
	req.Header.Set("X-Myriagent-Csrf", "1")
	req.Header.Set("Origin", o.origin)
	resp, err := o.client.Do(req)
	if err != nil {
		o.t.Fatal(err)
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	if resp.StatusCode != 201 {
		o.t.Fatalf("上傳 %d %v", resp.StatusCode, m)
	}
	return m
}

func uploadClaim(id, name string, data []byte) map[string]any {
	sum := sha256.Sum256(data)
	return map[string]any{"uploadId": id, "name": name, "size": len(data), "sha256": hex.EncodeToString(sum[:])}
}

// mediaE2E：一個 hub、一台配對好的 agent（政策 Control）、一條瀏覽器通道與 agent 上的一個對話
type mediaE2E struct {
	l   *hubserver.Local
	o   *owner
	h   *Hub
	tv  *testView
	s   *syncer
	b   *browser
	id  string // 本機對話 id
	sid string // 伺服器上的對話 id
	dev string
}

func newMediaE2E(t *testing.T) *mediaE2E {
	t.Helper()
	t.Cleanup(hubserver.SetMediaLimitsForTest(1<<30, 0))
	l, err := hubserver.StartLocal(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(l.Close)
	o := newOwner(t, l)
	loginOwner(t, o)
	h, tv := newTestHub(t)
	s := pairAgent(t, l, o, h, tv)
	t.Cleanup(s.stopConnection)
	tv.send(map[string]any{"cmd": "syncSetPolicy", "remoteControlLevel": "Control"})
	id := tv.newDraft()
	tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "你好"})
	tv.wait("本機回覆", func(m map[string]any) bool { return itemHTML(m, "Assistant", "收到：你好") })
	s.mu.Lock()
	dev := s.cfg.DeviceID
	s.mu.Unlock()
	e := &mediaE2E{l: l, o: o, h: h, tv: tv, s: s, id: id, sid: syncproto.ServerConversationID(dev, id), dev: dev}
	e.b = o.browser()
	e.b.cmd(map[string]any{"cmd": "ready", "mode": "main"})
	e.b.wait("清單有這個對話", func(m map[string]any) bool {
		items, _ := m["items"].([]any)
		if m["type"] == "init" {
			items, _ = m["conversations"].([]any)
		}
		for _, x := range items {
			if c, _ := x.(map[string]any); c["id"] == e.sid && c["deviceOnline"] == true {
				return true
			}
		}
		return false
	})
	return e
}

func TestMediaUploadAddUploadedE2E(t *testing.T) {
	e := newMediaE2E(t)
	data := []byte("這是網頁上傳的報告內容")
	if m := e.o.putUpload("up1", data); m["sha256"] == nil {
		t.Fatalf("上傳回應 %v", m)
	}
	claim := uploadClaim("up1", "報告 2026.txt", data)

	// 雜湊對不上：伺服器簽之前就拒絕（不轉給電腦）
	bad := uploadClaim("up1", "報告 2026.txt", []byte("別的內容……………………"))
	bad["size"] = len(data)
	_, cid := e.b.cmd(map[string]any{"cmd": "addUploaded", "conversationId": e.sid, "uploads": []any{bad}})
	if r := e.b.result(cid); r["state"] != "rejected" || r["code"] != "invalid" || !strings.Contains(r["message"].(string), "重新上傳") {
		t.Fatalf("對不上的上傳要立即拒絕：%v", r)
	}

	_, cid = e.b.cmd(map[string]any{"cmd": "addUploaded", "conversationId": e.sid, "uploads": []any{claim}})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("addUploaded：%v", r)
	}
	atts := e.tv.waitAttachments(e.id, 1)
	a := atts[0].(map[string]any)
	if a["name"] != "報告 2026.txt" {
		t.Fatalf("附件名稱 %v", a)
	}
	if b, err := os.ReadFile(a["path"].(string)); err != nil || !bytes.Equal(b, data) {
		t.Fatalf("附件內容不對：%v %q", err, b)
	}
	e.h.mu.Lock()
	imported := e.h.convs[e.id].attState().uploadAttachments["up1"]
	e.h.mu.Unlock()
	if imported != a["id"] {
		t.Fatalf("上傳 id 要對到匯入後的附件 id：%v %v", imported, a["id"])
	}

	// 以上傳 id 移除（14.19）
	_, cid = e.b.cmd(map[string]any{"cmd": "removeAttachment", "conversationId": e.sid, "id": "up1"})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("removeAttachment：%v", r)
	}
	e.tv.waitAttachments(e.id, 0)
	if _, err := os.Stat(a["path"].(string)); err == nil {
		t.Fatal("移除後要刪掉附件的檔")
	}
}

func TestMediaUploadDraftConversationCreateE2E(t *testing.T) {
	e := newMediaE2E(t)
	data := []byte("草稿上附加的檔")
	e.o.putUpload("draftup", data)

	e.b.cmd(map[string]any{"cmd": "newConversation", "paneId": "p9"})
	d := e.b.wait("伺服器草稿", func(m map[string]any) bool { return m["type"] == "conversation" && m["paneId"] == "p9" })
	draft := d["conversationId"].(string)
	_, cid := e.b.cmd(map[string]any{"cmd": "addUploaded", "conversationId": draft, "uploads": []any{uploadClaim("draftup", "附件.txt", data)}})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("草稿的 addUploaded：%v", r)
	}
	_, cid = e.b.cmd(map[string]any{"cmd": "send", "conversationId": draft, "text": "看一下附件"})
	if r := e.b.result(cid); r["state"] != "done" {
		t.Fatalf("草稿送出：%v", r)
	}
	// 電腦上建好對話、下載上傳、和第一則一起送（本機的檢視沒開這個對話：直接看中樞）
	deadline := time.Now().Add(20 * time.Second)
	var user *Item
	var reply bool
	for time.Now().Before(deadline) && (user == nil || !reply) {
		e.h.mu.Lock()
		for _, c := range e.h.convs {
			for _, it := range c.Items {
				if it.Kind == "User" && len(it.Attachments) == 1 && it.Attachments[0].Name == "附件.txt" {
					user = it
				}
				if user != nil && it.Kind == "Assistant" && strings.Contains(it.HTML, "收到：看一下附件") {
					reply = true
				}
			}
		}
		e.h.mu.Unlock()
		time.Sleep(50 * time.Millisecond)
	}
	if user == nil || !reply || !strings.Contains(user.HTML, "看一下附件") {
		t.Fatalf("新對話的第一則要帶附件並送出：%+v %v", user, reply)
	}
}

func TestMediaUploadOfflineTransferRejected(t *testing.T) {
	e := newMediaE2E(t)
	data := []byte("x")
	e.o.putUpload("u9", data)
	// 電腦這邊沒有連線（直接呼叫執行者）：收不到上傳，以 unsupported 拒絕、計數不留下
	e.s.stopConnection()
	deadline := time.Now().Add(5 * time.Second)
	for e.s.canTransfer() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	code, _ := e.s.rem.uploadsExec(map[string]any{"cmd": "addUploaded", "conversationId": e.sid, "uploads": []any{map[string]any{
		"uploadId": "u9", "name": "x.txt", "size": float64(1), "sha256": uploadClaim("u9", "x", data)["sha256"]}}}, false)
	if code != syncproto.CodeUnsupported {
		t.Fatalf("沒有連線要 unsupported：%q", code)
	}
	e.h.mu.Lock()
	st := e.h.convs[e.id].attState()
	busy := st.importing != 0 || len(st.uploadInFlight) != 0
	e.h.mu.Unlock()
	if busy {
		t.Fatal("拒絕時不能留下計數")
	}
}
