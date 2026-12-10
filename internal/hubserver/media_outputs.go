package hubserver

import (
	"strings"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

func init() {
	for _, cmd := range []string{"fileFetch", "listFiles", "fileSearch"} {
		registerOutputRewriter(cmd, rewriteMediaOutput)
	}
}
func rewriteMediaOutput(g *gateway, dev string, msg map[string]any) (map[string]any, bool) {
	local, _ := msg["conversationId"].(string)
	cid := syncproto.ServerConversationID(dev, local)
	c := g.convs[cid]
	if c == nil || c.deviceID != dev {
		return nil, false
	}
	typ, _ := msg["type"].(string)
	out := map[string]any{}
	for _, k := range []string{"type", "requestId", "conversationId", "error", "query", "root", "parent", "path", "truncated"} {
		if v, ok := msg[k]; ok {
			out[k] = v
		}
	}
	record := func(ref, purpose string) string {
		if !syncproto.IsMediaRef(ref) {
			return ""
		}
		now := time.Now().UnixMilli()
		_, err := g.s.st.db.Exec(`INSERT OR IGNORE INTO media_refs(device_id,ref,conv_id,item_id,purpose,created_at)VALUES(?,?,?,?,?,?)`, dev, ref, cid, "", purpose, now)
		if err != nil {
			return ""
		}
		return syncproto.MediaKey(dev, ref)
	}
	if typ == "fileRef" {
		out["url"] = nil
		if msg["error"] != nil {
			if msg["error"] != "這個檔案不在對話的資料夾裡" {
				out["error"] = "這個檔案不能從網頁讀取"
			}
			return out, true
		}
		ref, _ := msg["ref"].(string)
		key := record(ref, "file")
		if key == "" {
			return nil, false
		}
		out["url"] = "/f/" + key
		out["name"] = syncproto.CleanFileName(stringValue(msg["name"]))
		out["size"] = msg["size"]
		out["expiresAt"] = time.Now().Add(15 * time.Minute).UnixMilli()
		return out, true
	}
	field := "entries"
	if typ == "fileSearch" {
		field = "results"
	}
	list, _ := msg[field].([]any)
	entries := []any{}
	for _, raw := range list {
		entry, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		e := map[string]any{}
		for _, k := range []string{"name", "path", "kind", "size", "modified", "hidden", "relativePath", "fullPath"} {
			if v, ok := entry[k]; ok {
				e[k] = v
			}
		}
		ref, _ := entry["ref"].(string)
		key := record(ref, "list")
		if key != "" {
			e["url"] = "/m/" + key
			e["thumbUrl"] = "/t/" + key + "?s=320"
		}
		entries = append(entries, e)
	}
	out[field] = entries
	return out, true
}
func stringValue(v any) string { s, _ := v.(string); return strings.TrimSpace(s) }
