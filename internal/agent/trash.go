package agent

import (
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// 對話回收區（docs/web-protocol.md 的 trash；C# 的 Hub/ConversationTrash.cs）：遠端 delete 不直接刪對話資料夾，改搬進
// <資料根>/conversations-trash/{id}（同一個磁碟，搬移就是改名），旁邊放資訊檔 {id}.trash.json，保留 30 天後清掉。
// 搬進來之前一定先在對話資料夾寫「伺服器已刪除」旁檔（sync-server-deleted.json）：之後不論還原或手動搬回，都是 localOnly、不再發布。
// 本機自己按的刪除照舊直接刪（回收區只收遠端的，C# 同）。配對與否都可以用（解除配對之後回收區照樣在）。
// 搬不動的（檔案被占用）記在 pending-moves.json，下次啟動補搬。

const (
	trashRetentionMs  = 30 * 24 * 60 * 60 * 1000
	trashInfoSuffix   = ".trash.json"
	trashPendingFile  = "pending-moves.json"
	serverDeletedFile = "sync-server-deleted.json"

	trashRestoredText      = "已從回收區還原"
	trashRestoreFailedText = "還原不了：同名的對話已存在或已不在回收區"
)

// trashNow 讓測試可以調時鐘
var trashNow = func() int64 { return time.Now().UnixMilli() }

// trashIDRe：可以搬進回收區、從回收區清掉的對話 id（app 建立的資料夾名稱）；其他資料夾一律不動，也擋掉路徑跳脫
var trashIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

func trashableID(id string) bool { return trashIDRe.MatchString(id) }

// trashIsExpired：超過保留期（剛好 30 天還留著，多 1 毫秒才清；時鐘倒退時不清）
func trashIsExpired(trashedAt, now int64) bool { return now-trashedAt > trashRetentionMs }

type trashInfo struct {
	TrashedAt int64  `json:"trashedAt"`
	CommandID string `json:"commandId,omitempty"`
	Issuer    string `json:"issuer,omitempty"`
	Title     string `json:"title,omitempty"`
}

type trashPendingMove struct {
	ConversationID string `json:"conversationId"`
	trashInfo
}

// trashState 是一個中樞的回收區狀態（遠端刪除的標記、搬移的鎖、背景清理的停止）
type trashState struct {
	mu     sync.Mutex // 搬移與 pending 檔的讀改寫排隊
	remote map[string]bool
	stop   chan struct{}
	once   sync.Once
}

var trashStates sync.Map // *Hub → *trashState

func trashOf(h *Hub) *trashState {
	if v, ok := trashStates.Load(h); ok {
		return v.(*trashState)
	}
	v, _ := trashStates.LoadOrStore(h, &trashState{remote: map[string]bool{}, stop: make(chan struct{})})
	return v.(*trashState)
}

func trashDir(h *Hub) string { return filepath.Join(h.root, "conversations-trash") }

func trashInfoPath(h *Hub, id string) string { return filepath.Join(trashDir(h), id+trashInfoSuffix) }

func writeTrashInfo(h *Hub, id string, info trashInfo) { writeJSON(trashInfoPath(h, id), info) }

func readTrashInfo(h *Hub, id string) (trashInfo, bool) {
	var info trashInfo
	b, err := os.ReadFile(trashInfoPath(h, id))
	if err != nil || json.Unmarshal(b, &info) != nil || info.TrashedAt <= 0 {
		return trashInfo{}, false
	}
	return info, true
}

// ensureServerDeleted：資料夾有「伺服器已刪除」旁檔（已有就不重寫，保留第一次的時間）；寫不進去回 false
func ensureServerDeleted(dir string, atMs int64) bool {
	p := filepath.Join(dir, serverDeletedFile)
	if _, err := os.Stat(p); err == nil {
		return true
	}
	b, _ := json.Marshal(map[string]int64{"at": atMs})
	return os.WriteFile(p, b, 0o600) == nil
}

func readPending(h *Hub) []trashPendingMove {
	var f struct {
		Moves []trashPendingMove `json:"moves"`
	}
	b, err := os.ReadFile(filepath.Join(trashDir(h), trashPendingFile))
	if err != nil || json.Unmarshal(b, &f) != nil {
		return nil
	}
	out := f.Moves[:0]
	for _, m := range f.Moves {
		if trashableID(m.ConversationID) {
			out = append(out, m)
		}
	}
	return out
}

func writePending(h *Hub, moves []trashPendingMove) {
	p := filepath.Join(trashDir(h), trashPendingFile)
	if len(moves) == 0 {
		_ = os.Remove(p)
		return
	}
	writeJSON(p, map[string]any{"moves": moves})
}

func (t *trashState) recordPending(h *Hub, id string, info trashInfo) {
	t.mu.Lock()
	defer t.mu.Unlock()
	moves := readPending(h)
	kept := moves[:0]
	for _, m := range moves {
		if m.ConversationID != id {
			kept = append(kept, m)
		}
	}
	writePending(h, append(kept, trashPendingMove{ConversationID: id, trashInfo: info}))
}

func (t *trashState) clearPending(h *Hub, id string) {
	moves := readPending(h)
	kept := moves[:0]
	for _, m := range moves {
		if m.ConversationID != id {
			kept = append(kept, m)
		}
	}
	if len(kept) != len(moves) {
		writePending(h, kept)
	}
}

// move 把 conversations/{id} 搬進回收區：先寫伺服器已刪除旁檔、再寫資訊檔（TrashedAt 是搬的當下）、改名。
// 原資料夾不在＝沒有東西要搬，回 true；回收區已有同一個 id 的舊資料夾時換成這一份。失敗回 false（呼叫端記 pending）
func (t *trashState) move(h *Hub, id string, info trashInfo) bool {
	if !trashableID(id) {
		log.Printf("回收區：對話 id %q 不是 app 建立的資料夾名稱，不搬", id)
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	src, dst := h.convDir(id), filepath.Join(trashDir(h), id)
	if _, err := os.Stat(src); err != nil {
		return os.IsNotExist(err)
	}
	if _, err := os.Stat(filepath.Join(src, "meta.json")); err == nil && !ensureServerDeleted(src, info.TrashedAt) {
		log.Printf("回收區：對話 %s 的伺服器刪除旁檔寫不進去，這次不搬", id)
		return false
	}
	if os.MkdirAll(trashDir(h), 0o700) != nil {
		return false
	}
	info.TrashedAt = trashNow()
	writeTrashInfo(h, id, info)
	if _, err := os.Stat(dst); err == nil && os.RemoveAll(dst) != nil {
		log.Printf("回收區：對話 %s 的舊資料夾清不掉，這次不搬", id)
		return false
	}
	if err := os.Rename(src, dst); err != nil {
		log.Printf("對話 %s 移到回收區失敗：%v", id, err)
		return false
	}
	return true
}

// purge 清掉超過保留期的（資料夾與資訊檔）；回清掉的數目。沒有資訊檔的資料夾從現在起算（補寫資訊檔）；
// 資料夾已不在、超過保留期的資訊檔一併刪掉；id 不合格的一律不動
func (t *trashState) purge(h *Hub) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	ents, err := os.ReadDir(trashDir(h))
	if err != nil {
		return 0
	}
	now, purged := trashNow(), 0
	dirs := map[string]bool{}
	for _, e := range ents {
		if e.IsDir() && trashableID(e.Name()) {
			dirs[e.Name()] = true
		}
	}
	for id := range dirs {
		info, ok := readTrashInfo(h, id)
		if !ok {
			writeTrashInfo(h, id, trashInfo{TrashedAt: now})
			continue
		}
		if !trashIsExpired(info.TrashedAt, now) {
			continue
		}
		if os.RemoveAll(filepath.Join(trashDir(h), id)) == nil {
			_ = os.Remove(trashInfoPath(h, id))
			purged++
			log.Printf("回收區：對話 %s 超過 30 天，已清掉", id)
		}
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, trashInfoSuffix) {
			continue
		}
		id := strings.TrimSuffix(name, trashInfoSuffix)
		if trashableID(id) && !dirs[id] {
			if info, ok := readTrashInfo(h, id); ok && trashIsExpired(info.TrashedAt, now) {
				_ = os.Remove(trashInfoPath(h, id))
			}
		}
	}
	return purged
}

type trashEntry struct {
	ID   string
	Info trashInfo
}

// list 回收區的對話（新到舊；只列資料夾還在、資訊檔讀得到的）。不碰 h.mu，可在任何 goroutine 呼叫
func (t *trashState) list(h *Hub) []trashEntry {
	ents, err := os.ReadDir(trashDir(h))
	if err != nil {
		return nil
	}
	var out []trashEntry
	for _, e := range ents {
		if !e.IsDir() || !trashableID(e.Name()) {
			continue
		}
		if info, ok := readTrashInfo(h, e.Name()); ok {
			out = append(out, trashEntry{e.Name(), info})
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Info.TrashedAt != out[j].Info.TrashedAt {
			return out[i].Info.TrashedAt > out[j].Info.TrashedAt
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// restore 從回收區搬回 conversations/{id}：回收區沒有、對話資料夾已有、資料夾裡沒有 meta.json（搬回去也載入不了）時回 false，什麼都不動。
// 搬回之前確認有伺服器已刪除旁檔（沒有就寫）：還原的對話一律只在這台。成功後拿掉資訊檔與 pending
func (t *trashState) restore(h *Hub, id string) bool {
	if !trashableID(id) {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	src, dst := filepath.Join(trashDir(h), id), h.convDir(id)
	if st, err := os.Stat(src); err != nil || !st.IsDir() {
		return false
	}
	if _, err := os.Lstat(dst); err == nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(src, "meta.json")); err != nil {
		return false
	}
	if !ensureServerDeleted(src, trashNow()) {
		log.Printf("回收區：對話 %s 的伺服器刪除旁檔寫不進去，不還原", id)
		return false
	}
	if os.MkdirAll(filepath.Dir(dst), 0o700) != nil {
		return false
	}
	if err := os.Rename(src, dst); err != nil {
		log.Printf("對話 %s 從回收區還原失敗：%v", id, err)
		return false
	}
	_ = os.Remove(trashInfoPath(h, id))
	t.clearPending(h, id)
	return true
}

// loadConversationDir 把一個對話資料夾載進記憶體（同 loadConversations 的單一對話版）；回 nil＝載不了
func (h *Hub) loadConversationDir(id string) *Conv {
	dir := h.convDir(id)
	var meta ConvMeta
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || json.Unmarshal(b, &meta) != nil || meta.ID == "" || meta.Ephemeral {
		return nil
	}
	c := &Conv{Meta: meta}
	c.init()
	if b, err := os.ReadFile(filepath.Join(dir, "items.json")); err == nil {
		_ = json.Unmarshal(b, &c.Items)
	}
	for _, it := range c.Items {
		if it.Status == "Running" || it.Status == "Waiting" {
			it.Status = "Cancelled"
		}
	}
	return c
}

// ---- 掛到中樞 ----

func init() {
	// 遠端的 delete 才進回收區：標記這個對話，等 deleteConversation 呼叫刪除掛鉤時照標記處理
	registerCommandInterceptor(func(h *Hub, v *View, msg map[string]any) bool {
		if v.mode == "remote" && str(msg, "cmd") == "delete" {
			if id := str(msg, "conversationId"); id != "" {
				t := trashOf(h)
				t.mu.Lock()
				t.remote[id] = true
				t.mu.Unlock()
			}
		}
		return false
	})
	registerDeleteHook(func(h *Hub, c *Conv) bool {
		policyOf(h).forget(c.Meta.ID)
		t := trashOf(h)
		t.mu.Lock()
		isRemote := t.remote[c.Meta.ID]
		delete(t.remote, c.Meta.ID)
		t.mu.Unlock()
		if !isRemote {
			return false
		}
		info := trashInfo{TrashedAt: trashNow(), Title: c.Meta.Title}
		if !t.move(h, c.Meta.ID, info) {
			// 搬不動：絕不因此把對話整個刪掉；資料夾留在原處、記 pending，下次啟動補搬
			ensureServerDeleted(h.convDir(c.Meta.ID), info.TrashedAt)
			t.recordPending(h, c.Meta.ID, info)
		}
		return true
	})
	registerStartHook(trashStart)
	registerShutdownHook(func(h *Hub) { trashOf(h).once.Do(func() { close(trashOf(h).stop) }) })
	registerCommand("syncListTrash", func(h *Hub, v *View, _ *Conv, msg map[string]any) { h.listTrashTo(v) })
	registerCommand("syncRestoreTrash", func(h *Hub, v *View, _ *Conv, msg map[string]any) {
		id, ok := msg["conversationId"].(string)
		if !ok {
			log.Printf("syncRestoreTrash 沒有 conversationId：忽略")
			return
		}
		if h.restoreFromTrash(id) {
			h.toastLevel(v, trashRestoredText, "info")
		} else {
			h.toastLevel(v, trashRestoreFailedText, "error")
		}
		h.listTrashTo(v)
	})
}

// trashStart：啟動時補搬 pending、清過期，之後每小時清一次（goroutine，不持有 h.mu）
func trashStart(h *Hub) {
	t := trashOf(h)
	h.completePendingTrash()
	t.purge(h)
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		select {
		case <-t.stop:
			return
		case <-tick.C:
			t.purge(h)
		}
	}
}

// completePendingTrash：上次沒搬成的遠端刪除（資料夾還在 conversations 裡、已被載進記憶體）：從清單拿掉再試一次
func (h *Hub) completePendingTrash() {
	t := trashOf(h)
	t.mu.Lock()
	moves := readPending(h)
	t.mu.Unlock()
	if len(moves) == 0 {
		return
	}
	changed := false
	for _, m := range moves {
		h.mu.Lock()
		if c := h.convs[m.ConversationID]; c != nil {
			h.restartSession(c)
			delete(h.convs, m.ConversationID)
			changed = true
		}
		h.mu.Unlock()
		if t.move(h, m.ConversationID, m.trashInfo) {
			t.mu.Lock()
			t.clearPending(h, m.ConversationID)
			t.mu.Unlock()
		}
	}
	if changed {
		h.mu.Lock()
		h.pushConversations()
		h.mu.Unlock()
	}
}

// restoreFromTrash（持有 h.mu）：清單裡已有同一個 id、對話資料夾已存在、回收區沒有它時失敗；成功就載進清單，只在這台（localOnly）
func (h *Hub) restoreFromTrash(id string) bool {
	if _, exists := h.convs[id]; exists {
		return false
	}
	t := trashOf(h)
	if !t.restore(h, id) {
		return false
	}
	policyOf(h).markServerDeleted(id)
	c := h.loadConversationDir(id)
	if c == nil {
		return true // 資料夾已搬回（下次啟動會載入）；這次載不了也算還原成功
	}
	h.convs[id] = c
	h.pushConversations()
	return true
}

// listTrashTo：列舉回收區在背景讀磁碟，結果只送給發問的視窗
func (h *Hub) listTrashTo(v *View) {
	go func() {
		entries := trashOf(h).list(h)
		out := make([]map[string]any, 0, len(entries))
		for _, e := range entries {
			out = append(out, map[string]any{
				"conversationId": e.ID, "title": nilIfEmpty(e.Info.Title), "trashedAt": e.Info.TrashedAt,
				"issuer": nilIfEmpty(e.Info.Issuer), "commandId": nilIfEmpty(e.Info.CommandID), "expiresAt": e.Info.TrashedAt + trashRetentionMs,
			})
		}
		h.mu.Lock()
		h.sendTo(v, map[string]any{"type": "trash", "entries": out})
		h.mu.Unlock()
	}()
}
