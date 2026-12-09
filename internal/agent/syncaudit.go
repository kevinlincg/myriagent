package agent

import (
	"bufio"
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"time"
)

// 遠端操作紀錄的檢視（docs/web-protocol.md 的 remoteAudit、remoteAuditExport；C# 的 LocalSyncViewRules）：
// 讀 sync/remote-audit.log（sync_remote.go 每筆遠端指令寫一行 JSON，含被拒的），保留 180 天；
// 新到舊依 (at, seq) 排，seq 是這一行在檔案裡的行號（從 1 起，追加不會變）；下一頁以最舊一筆的 (at, seq) 當 before、beforeSeq。

const (
	auditDefaultLimit = 50
	auditMaxLimit     = 200
	auditRetentionMs  = 180 * 24 * 60 * 60 * 1000

	auditExportUnpairedText = "這台還沒配對，沒有遠端操作紀錄可以匯出"
)

type auditRow struct {
	Seq int64
	At  int64
	raw map[string]any
}

func (a auditRow) view() map[string]any {
	str := func(k string) any {
		if s, _ := a.raw[k].(string); s != "" {
			return s
		}
		return nil
	}
	state, _ := a.raw["state"].(string)
	code, _ := a.raw["code"].(string)
	switch state {
	case "done", "rejected", "unknown", "executing":
	case "":
		state = "unknown"
		if code != "" {
			state = "rejected" // 閘門前就被拒的沒有 state
		}
	default:
		state = "unknown"
	}
	tier := 0
	if f, ok := a.raw["tier"].(float64); ok {
		tier = int(f)
	}
	return map[string]any{
		"seq": a.Seq, "at": a.At, "commandId": str("cid"), "cmd": str("cmd"), "conversationId": str("conversationId"),
		"issuer": str("issuer"), "tier": tier, "fullAccess": false, "policy": nil,
		"state": state, "code": nilIfEmpty(code), "defaultPassword": false, "count": 1,
	}
}

// readAuditRows 讀整份紀錄、丟掉壞行與超過保留期的，新到舊
func readAuditRows(root string, now int64) []auditRow {
	f, err := os.Open(filepath.Join(syncDir(root), "remote-audit.log"))
	if err != nil {
		return nil
	}
	defer f.Close()
	var rows []auditRow
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	var seq int64
	for sc.Scan() {
		seq++
		var m map[string]any
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		at, ok := m["at"].(float64)
		if !ok || now-int64(at) > auditRetentionMs {
			continue
		}
		rows = append(rows, auditRow{Seq: seq, At: int64(at), raw: m})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].At != rows[j].At {
			return rows[i].At > rows[j].At
		}
		return rows[i].Seq > rows[j].Seq
	})
	return rows
}

// auditPage 取一頁：多讀一筆判斷 hasMore，只送前 limit 筆
func auditPage(rows []auditRow, before, beforeSeq *int64, limit int) map[string]any {
	entries := make([]map[string]any, 0, limit)
	more := false
	for _, r := range rows {
		if before != nil {
			if beforeSeq != nil {
				if !(r.At < *before || r.At == *before && r.Seq < *beforeSeq) {
					continue
				}
			} else if r.At >= *before {
				continue
			}
		}
		if len(entries) == limit {
			more = true
			break
		}
		entries = append(entries, r.view())
	}
	return map[string]any{"type": "remoteAudit", "entries": entries, "hasMore": more}
}

// optionalCount：省略或 null 回 (nil, true)；0 以上、放得進 int64 的整數回值；其他（字串、小數、布林、負數、太大）回 ok=false
func optionalCount(msg map[string]any, key string) (*int64, bool) {
	v, present := msg[key]
	if !present || v == nil {
		return nil, true
	}
	var f float64
	ok := true
	switch x := v.(type) {
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		ok = false
	}
	if !ok || f < 0 || f != math.Trunc(f) || f >= 1<<53 {
		return nil, false
	}
	n := int64(f)
	return &n, true
}

// parseAuditRequest：before、beforeSeq 是 0 以上的整數或省略，beforeSeq 只能和 before 一起；limit 1～200、省略是 50；任一項不合格回 ok=false
func parseAuditRequest(msg map[string]any) (before, beforeSeq *int64, limit int, ok bool) {
	var ok1, ok2, ok3 bool
	before, ok1 = optionalCount(msg, "before")
	beforeSeq, ok2 = optionalCount(msg, "beforeSeq")
	if !ok1 || !ok2 || beforeSeq != nil && before == nil {
		return nil, nil, 0, false
	}
	l, ok3 := optionalCount(msg, "limit")
	if !ok3 {
		return nil, nil, 0, false
	}
	if l == nil {
		return before, beforeSeq, auditDefaultLimit, true
	}
	if *l < 1 || *l > auditMaxLimit {
		return nil, nil, 0, false
	}
	return before, beforeSeq, int(*l), true
}

// auditDeviceID：已配對回這台的電腦 id；未配對回空字串
func auditDeviceID(h *Hub) string {
	s := syncerOf(h)
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return ""
	}
	return s.cfg.DeviceID
}

func init() {
	registerCommand("syncLoadRemoteAudit", func(h *Hub, v *View, _ *Conv, msg map[string]any) {
		before, beforeSeq, limit, ok := parseAuditRequest(msg)
		if !ok {
			log.Printf("syncLoadRemoteAudit 的參數不合格：忽略")
			return
		}
		paired := auditDeviceID(h) != ""
		root := h.root
		go func() {
			var rows []auditRow
			if paired { // 未配對回空的一頁
				rows = readAuditRows(root, time.Now().UnixMilli())
			}
			page := auditPage(rows, before, beforeSeq, limit)
			h.mu.Lock()
			h.sendTo(v, page)
			h.mu.Unlock()
		}()
	})
	registerCommand("syncExportRemoteAudit", func(h *Hub, v *View, _ *Conv, msg map[string]any) {
		dev, root := auditDeviceID(h), h.root
		go func() {
			res := exportRemoteAudit(root, dev, time.Now())
			h.mu.Lock()
			h.sendTo(v, res)
			h.mu.Unlock()
		}()
	})
}

// exportRemoteAudit 匯出到 sync/remote-audit/{deviceId}-yyyyMMdd-HHmmss.jsonl（每列一個 JSON 物件、UTF-8、LF）；
// 成功 error 是 null；失敗 path 是 null、count 是 0、error 是給人看的說明
func exportRemoteAudit(root, deviceID string, now time.Time) map[string]any {
	fail := func(msg string) map[string]any {
		return map[string]any{"type": "remoteAuditExport", "path": nil, "count": 0, "error": msg}
	}
	if deviceID == "" {
		return fail(auditExportUnpairedText)
	}
	rows := readAuditRows(root, now.UnixMilli())
	dir := filepath.Join(syncDir(root), "remote-audit")
	path := filepath.Join(dir, deviceID+"-"+now.Format("20060102-150405")+".jsonl")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fail("匯出失敗：" + err.Error())
	}
	var out []byte
	for i := len(rows) - 1; i >= 0; i-- { // 舊到新，同紀錄檔的順序
		b, _ := json.Marshal(rows[i].view())
		out = append(append(out, b...), '\n')
	}
	if err := os.WriteFile(path, out, 0o600); err != nil {
		return fail("匯出失敗：" + err.Error())
	}
	return map[string]any{"type": "remoteAuditExport", "path": path, "count": len(rows), "error": nil}
}
