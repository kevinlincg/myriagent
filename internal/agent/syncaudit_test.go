package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// 寫幾行紀錄（at 由小到大，同一毫秒的列用 sameAt 控制）
func writeAudit(t *testing.T, root string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(syncDir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(syncDir(root), "remote-audit.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func auditLine(at int64, cid, cmd, state, code string) string {
	m := map[string]any{"at": at, "cid": cid, "cmd": cmd, "issuer": "Chrome・Windows", "tier": 1}
	if state != "" {
		m["state"] = state
	}
	if code != "" {
		m["code"] = code
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func pairedStub(h *Hub) {
	s := &syncer{h: h, root: h.root, cfg: &syncConfig{DeviceID: syncproto.NewDeviceID()}}
	s.pub.init()
	syncers.Store(h, s)
}

func ids(page map[string]any) string {
	var out []string
	for _, e := range page["entries"].([]map[string]any) {
		out = append(out, e["commandId"].(string))
	}
	return strings.Join(out, ",")
}

func TestAuditPagingBoundaries(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UnixMilli()
	// seq 1..5；seq 2、3、4 同一毫秒
	writeAudit(t, root,
		auditLine(now-5000, "c1", "send", "done", ""),
		auditLine(now-3000, "c2", "stop", "done", ""),
		auditLine(now-3000, "c3", "send", "rejected", "policy"),
		auditLine(now-3000, "c4", "approve", "done", ""),
		auditLine(now-1000, "c5", "send", "done", ""),
	)
	rows := readAuditRows(root, now)
	p := auditPage(rows, nil, nil, 2)
	if ids(p) != "c5,c4" || p["hasMore"] != true {
		t.Fatalf("第一頁 %s %v", ids(p), p["hasMore"])
	}
	// 下一頁：以這一頁最舊一筆的 (at, seq) 翻頁，同一毫秒的列不重複也不漏
	at, seq := now-3000, int64(4)
	p = auditPage(rows, &at, &seq, 2)
	if ids(p) != "c3,c2" || p["hasMore"] != true {
		t.Fatalf("第二頁 %s %v", ids(p), p["hasMore"])
	}
	seq = 2
	p = auditPage(rows, &at, &seq, 2)
	if ids(p) != "c1" || p["hasMore"] != false {
		t.Fatalf("第三頁 %s %v", ids(p), p["hasMore"])
	}
	// 剛好一頁沒有更多：hasMore false；limit＝筆數
	p = auditPage(rows, nil, nil, 5)
	if len(p["entries"].([]map[string]any)) != 5 || p["hasMore"] != false {
		t.Fatalf("剛好 5 筆 %v", p["hasMore"])
	}
	p = auditPage(rows, nil, nil, 4)
	if p["hasMore"] != true {
		t.Fatal("多一筆就是 hasMore")
	}
	// before 單獨用：嚴格早於
	p = auditPage(rows, &at, nil, 10)
	if ids(p) != "c1" {
		t.Fatalf("只有 before：%s", ids(p))
	}
	// 空紀錄
	if p := auditPage(nil, nil, nil, 50); len(p["entries"].([]map[string]any)) != 0 || p["hasMore"] != false {
		t.Fatalf("空頁 %v", p)
	}
}

func TestAuditEntryShapeAndRetention(t *testing.T) {
	root := t.TempDir()
	now := time.Now().UnixMilli()
	writeAudit(t, root,
		auditLine(now-181*24*3600*1000, "old", "send", "done", ""), // 超過 180 天
		"不是 JSON",
		auditLine(now-2000, "rej", "send", "", "policy"), // 閘門前被拒：沒有 state
		auditLine(now-1000, "odd", "send", "weird", ""),  // 不認得的 state
		`{"at":`+fmt.Sprint(now)+`,"cid":"run","cmd":"x","state":"executing"}`,
	)
	rows := readAuditRows(root, now)
	if len(rows) != 3 {
		t.Fatalf("壞行與過期的要丟掉：%d", len(rows))
	}
	v := map[string]map[string]any{}
	for _, r := range rows {
		e := r.view()
		v[e["commandId"].(string)] = e
	}
	if v["rej"]["state"] != "rejected" || v["rej"]["code"] != "policy" || v["rej"]["issuer"] != "Chrome・Windows" {
		t.Fatalf("被拒 %v", v["rej"])
	}
	if v["odd"]["state"] != "unknown" || v["run"]["state"] != "executing" || v["run"]["issuer"] != nil || v["run"]["code"] != nil {
		t.Fatalf("state %v %v", v["odd"], v["run"])
	}
	if v["rej"]["seq"].(int64) != 3 || v["rej"]["count"] != 1 || v["rej"]["fullAccess"] != false || v["rej"]["conversationId"] != nil {
		t.Fatalf("欄位 %v", v["rej"])
	}
	if got := readAuditRows(t.TempDir(), now); len(got) != 0 {
		t.Fatal("沒有紀錄檔回空")
	}
}

func TestParseAuditRequest(t *testing.T) {
	type r struct {
		msg map[string]any
		ok  bool
		lim int
	}
	for i, c := range []r{
		{map[string]any{}, true, 50},
		{map[string]any{"limit": 1.0}, true, 1},
		{map[string]any{"limit": 200.0}, true, 200},
		{map[string]any{"limit": 0.0}, false, 0},
		{map[string]any{"limit": 201.0}, false, 0},
		{map[string]any{"limit": 1.5}, false, 0},
		{map[string]any{"limit": "5"}, false, 0},
		{map[string]any{"limit": nil}, true, 50},
		{map[string]any{"before": 10.0, "beforeSeq": 3.0}, true, 50},
		{map[string]any{"beforeSeq": 3.0}, false, 0}, // beforeSeq 只能和 before 一起
		{map[string]any{"before": -1.0}, false, 0},
		{map[string]any{"before": "x"}, false, 0},
		{map[string]any{"before": true}, false, 0},
		{map[string]any{"before": 0.0}, true, 50},
		{map[string]any{"before": 1e300}, false, 0},
	} {
		_, _, lim, ok := parseAuditRequest(c.msg)
		if ok != c.ok || ok && lim != c.lim {
			t.Errorf("案例 %d %v → ok=%v lim=%d", i, c.msg, ok, lim)
		}
	}
}

func TestAuditCommandsViaView(t *testing.T) {
	h, tv := newTestHub(t)
	now := time.Now().UnixMilli()
	writeAudit(t, h.root, auditLine(now-2000, "a1", "send", "done", ""), auditLine(now-1000, "a2", "stop", "done", ""))

	// 未配對：空的一頁
	n := tv.mark()
	tv.send(map[string]any{"cmd": "syncLoadRemoteAudit"})
	m := tv.waitAfter(n, "remoteAudit", func(m map[string]any) bool { return m["type"] == "remoteAudit" })
	if es, _ := m["entries"].([]any); len(es) != 0 || m["hasMore"] != false {
		t.Fatalf("未配對要空頁：%v", m)
	}
	// 未配對匯出：失敗說明
	n = tv.mark()
	tv.send(map[string]any{"cmd": "syncExportRemoteAudit"})
	m = tv.waitAfter(n, "remoteAuditExport", func(m map[string]any) bool { return m["type"] == "remoteAuditExport" })
	if m["error"] != auditExportUnpairedText || m["path"] != nil || m["count"].(float64) != 0 {
		t.Fatalf("未配對匯出 %v", m)
	}

	pairedStub(h)
	t.Cleanup(func() { syncers.Delete(h) })
	n = tv.mark()
	tv.send(map[string]any{"cmd": "syncLoadRemoteAudit", "limit": 1})
	m = tv.waitAfter(n, "remoteAudit", func(m map[string]any) bool { return m["type"] == "remoteAudit" })
	es, _ := m["entries"].([]any)
	if len(es) != 1 || es[0].(map[string]any)["commandId"] != "a2" || m["hasMore"] != true {
		t.Fatalf("配對後第一頁 %v", m)
	}
	// 不合格的參數：整個忽略、不回覆
	n = tv.mark()
	for _, bad := range []map[string]any{{"limit": 0}, {"limit": 201}, {"before": "x"}, {"beforeSeq": 1}, {"limit": "50"}} {
		bad["cmd"] = "syncLoadRemoteAudit"
		tv.send(bad)
	}
	time.Sleep(150 * time.Millisecond)
	if tv.mark() != n {
		t.Fatal("不合格的參數要忽略、不回覆")
	}

	n = tv.mark()
	tv.send(map[string]any{"cmd": "syncExportRemoteAudit"})
	m = tv.waitAfter(n, "匯出", func(m map[string]any) bool { return m["type"] == "remoteAuditExport" })
	path, _ := m["path"].(string)
	if m["error"] != nil || path == "" || m["count"].(float64) != 2 {
		t.Fatalf("匯出 %v", m)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	if len(lines) != 2 || !strings.Contains(lines[0], `"a1"`) || !strings.Contains(lines[1], `"a2"`) || strings.Contains(string(b), "\r") {
		t.Fatalf("匯出內容 %q", b)
	}
	if filepath.Dir(path) != filepath.Join(syncDir(h.root), "remote-audit") || !strings.HasSuffix(path, ".jsonl") {
		t.Fatalf("匯出位置 %s", path)
	}
}
