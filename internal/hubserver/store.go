package hubserver

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	_ "modernc.org/sqlite" // 純 Go 的 SQLite（不用 cgo）
)

// store 是 hub.db（SQLite，WAL）：擁有者、工作階段、配對、裝置名冊、對話與項目、漫遊偏好、稽核。
// 只開一條連線（所有存取依序進行，不會有 SQLITE_BUSY）；個人用的伺服器量不大，簡單比快重要。
type store struct {
	db   *sql.DB
	path string
}

// schemaVersion：1＝第一波的結構；2＝第二波（開放 registerSchema 登記額外資料表；第二波只在這裡改這一次）
const schemaVersion = 2

var schema = []string{
	`CREATE TABLE IF NOT EXISTS kv(key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS owner(id INTEGER PRIMARY KEY CHECK(id=1), user_name TEXT NOT NULL, pw_hash TEXT NOT NULL,
		default_pw INTEGER NOT NULL, changed_at INTEGER NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS sessions(id_hash TEXT PRIMARY KEY, short_id TEXT NOT NULL UNIQUE, created_at INTEGER NOT NULL,
		last_seen_at INTEGER NOT NULL, last_uv_at INTEGER NOT NULL, idle_expires_at INTEGER NOT NULL, abs_expires_at INTEGER NOT NULL,
		ip_first TEXT, ip_last TEXT, user_agent TEXT, revoked INTEGER NOT NULL DEFAULT 0)`,
	`CREATE TABLE IF NOT EXISTS pairings(user_code TEXT PRIMARY KEY, device_code_hash TEXT NOT NULL UNIQUE, device_name TEXT, machine_name TEXT,
		user_name TEXT, pubkey TEXT NOT NULL, key_storage TEXT, app_version TEXT, ip TEXT, created_at INTEGER NOT NULL, expires_at INTEGER NOT NULL,
		state TEXT NOT NULL, last_poll_at INTEGER NOT NULL DEFAULT 0, device_id TEXT)`,
	`CREATE TABLE IF NOT EXISTS devices(id TEXT PRIMARY KEY, name TEXT NOT NULL, signed_name TEXT NOT NULL, machine_name TEXT, user_name TEXT,
		pubkey TEXT NOT NULL UNIQUE, key_storage TEXT, app_version TEXT, token_hash TEXT, prev_token_hash TEXT, prev_token_expires INTEGER NOT NULL DEFAULT 0,
		token_issued_at INTEGER NOT NULL DEFAULT 0, created_at INTEGER NOT NULL, last_seen_at INTEGER NOT NULL DEFAULT 0, revoked_at INTEGER NOT NULL DEFAULT 0,
		revoke_reason TEXT, removed INTEGER NOT NULL DEFAULT 0, policy TEXT, state TEXT)`,
	`CREATE TABLE IF NOT EXISTS conversations(id TEXT PRIMARY KEY, device_id TEXT NOT NULL, local_id TEXT NOT NULL, summary TEXT NOT NULL,
		header TEXT, composer TEXT, meta_hash TEXT, unread INTEGER NOT NULL DEFAULT 0, received_at INTEGER NOT NULL, UNIQUE(device_id, local_id))`,
	`CREATE TABLE IF NOT EXISTS items(conv_id TEXT NOT NULL, item_id TEXT NOT NULL, seq INTEGER NOT NULL, hash TEXT NOT NULL, json TEXT NOT NULL,
		PRIMARY KEY(conv_id, item_id))`,
	`CREATE INDEX IF NOT EXISTS items_seq ON items(conv_id, seq)`,
	`CREATE TABLE IF NOT EXISTS prefs(key TEXT PRIMARY KEY, value TEXT NOT NULL)`,
	`CREATE TABLE IF NOT EXISTS audit(seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, actor TEXT NOT NULL, ip TEXT, action TEXT NOT NULL,
		target TEXT, outcome TEXT NOT NULL, detail TEXT)`,
}

func openStore(path string) (*store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &store{db: db, path: path}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	_ = os.Chmod(path, 0o600)
	return s, nil
}

func (s *store) close() error { return s.db.Close() }

func (s *store) migrate() error {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM kv WHERE key='schema'`).Scan(&v)
	if v != "" {
		if n, _ := strconv.Atoi(v); n > schemaVersion {
			return fmt.Errorf("資料庫的結構版本 %d 比這一版的程式（%d）新：請用新版的程式，或還原舊的備份", n, schemaVersion)
		}
	}
	for _, q := range schema {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("建立資料表失敗：%w", err)
		}
	}
	// 從版本 1 升上來：核心的表不變，只是補上登記的額外資料表（全部 IF NOT EXISTS，舊資料庫原樣可用）
	for _, q := range schemaExtra {
		if _, err := s.db.Exec(q); err != nil {
			return fmt.Errorf("建立登記的資料表失敗：%w", err)
		}
	}
	_, err := s.db.Exec(`INSERT INTO kv(key,value) VALUES('schema',?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, strconv.Itoa(schemaVersion))
	return err
}

func (s *store) kvGet(key string) string {
	var v string
	_ = s.db.QueryRow(`SELECT value FROM kv WHERE key=?`, key).Scan(&v)
	return v
}

func (s *store) kvSet(key, value string) error {
	_, err := s.db.Exec(`INSERT INTO kv(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, value)
	return err
}

// ---- 擁有者 ----

type ownerRow struct {
	UserName  string
	PwHash    string
	DefaultPw bool
	ChangedAt int64
}

func (s *store) owner() (*ownerRow, error) {
	var o ownerRow
	var def int
	err := s.db.QueryRow(`SELECT user_name, pw_hash, default_pw, changed_at FROM owner WHERE id=1`).Scan(&o.UserName, &o.PwHash, &def, &o.ChangedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o.DefaultPw = def != 0
	return &o, nil
}

func (s *store) setOwner(o ownerRow) error {
	_, err := s.db.Exec(`INSERT INTO owner(id,user_name,pw_hash,default_pw,changed_at) VALUES(1,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET user_name=excluded.user_name, pw_hash=excluded.pw_hash, default_pw=excluded.default_pw, changed_at=excluded.changed_at`,
		o.UserName, o.PwHash, b2i(o.DefaultPw), o.ChangedAt)
	return err
}

// ---- 工作階段 ----

type sessionRow struct {
	IDHash, ShortID                 string
	CreatedAt, LastSeenAt, LastUvAt int64
	IdleExpiresAt, AbsExpiresAt     int64
	IPFirst, IPLast, UserAgent      string
	Revoked                         bool
}

func (s *store) insertSession(r sessionRow) error {
	_, err := s.db.Exec(`INSERT INTO sessions(id_hash,short_id,created_at,last_seen_at,last_uv_at,idle_expires_at,abs_expires_at,ip_first,ip_last,user_agent)
		VALUES(?,?,?,?,?,?,?,?,?,?)`, r.IDHash, r.ShortID, r.CreatedAt, r.LastSeenAt, r.LastUvAt, r.IdleExpiresAt, r.AbsExpiresAt, r.IPFirst, r.IPLast, r.UserAgent)
	return err
}

func scanSession(sc interface{ Scan(...any) error }) (*sessionRow, error) {
	var r sessionRow
	var rev int
	err := sc.Scan(&r.IDHash, &r.ShortID, &r.CreatedAt, &r.LastSeenAt, &r.LastUvAt, &r.IdleExpiresAt, &r.AbsExpiresAt, &r.IPFirst, &r.IPLast, &r.UserAgent, &rev)
	if err != nil {
		return nil, err
	}
	r.Revoked = rev != 0
	return &r, nil
}

const sessionCols = `id_hash,short_id,created_at,last_seen_at,last_uv_at,idle_expires_at,abs_expires_at,COALESCE(ip_first,''),COALESCE(ip_last,''),COALESCE(user_agent,''),revoked`

func (s *store) session(idHash string) (*sessionRow, error) {
	r, err := scanSession(s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE id_hash=?`, idHash))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *store) sessionByShort(short string) (*sessionRow, error) {
	r, err := scanSession(s.db.QueryRow(`SELECT `+sessionCols+` FROM sessions WHERE short_id=?`, short))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return r, err
}

func (s *store) touchSession(idHash string, now, idleExpires int64, ip string) error {
	_, err := s.db.Exec(`UPDATE sessions SET last_seen_at=?, idle_expires_at=?, ip_last=? WHERE id_hash=?`, now, idleExpires, ip, idHash)
	return err
}

func (s *store) markUserVerified(idHash string, now int64) error {
	_, err := s.db.Exec(`UPDATE sessions SET last_uv_at=? WHERE id_hash=? AND revoked=0`, now, idHash)
	return err
}

func (s *store) revokeSession(idHash string) (bool, error) {
	r, err := s.db.Exec(`UPDATE sessions SET revoked=1 WHERE id_hash=? AND revoked=0`, idHash)
	if err != nil {
		return false, err
	}
	n, _ := r.RowsAffected()
	return n > 0, nil
}

func (s *store) revokeAllSessionsExcept(keep string) (int, error) {
	r, err := s.db.Exec(`UPDATE sessions SET revoked=1 WHERE id_hash<>? AND revoked=0`, keep)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	return int(n), nil
}

func (s *store) activeSessions(now int64) ([]sessionRow, error) {
	rows, err := s.db.Query(`SELECT `+sessionCols+` FROM sessions WHERE revoked=0 AND idle_expires_at>? AND abs_expires_at>? ORDER BY last_seen_at DESC`, now, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []sessionRow
	for rows.Next() {
		r, err := scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *r)
	}
	return out, rows.Err()
}

func (s *store) pruneSessions(now int64) {
	_, _ = s.db.Exec(`DELETE FROM sessions WHERE (revoked=1 OR idle_expires_at<=? OR abs_expires_at<=?) AND last_seen_at < ?`, now, now, now-30*24*3600*1000)
}

// ---- 配對 ----

type pairingRow struct {
	UserCode, DeviceCodeHash, DeviceName, MachineName, UserName string
	PubKey, KeyStorage, AppVersion, IP, State, DeviceID         string
	CreatedAt, ExpiresAt, LastPollAt                            int64
}

const pairingCols = `user_code,device_code_hash,COALESCE(device_name,''),COALESCE(machine_name,''),COALESCE(user_name,''),pubkey,COALESCE(key_storage,''),
	COALESCE(app_version,''),COALESCE(ip,''),state,COALESCE(device_id,''),created_at,expires_at,last_poll_at`

func scanPairing(sc interface{ Scan(...any) error }) (*pairingRow, error) {
	var p pairingRow
	err := sc.Scan(&p.UserCode, &p.DeviceCodeHash, &p.DeviceName, &p.MachineName, &p.UserName, &p.PubKey, &p.KeyStorage, &p.AppVersion, &p.IP,
		&p.State, &p.DeviceID, &p.CreatedAt, &p.ExpiresAt, &p.LastPollAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &p, err
}

func (s *store) insertPairing(p pairingRow) error {
	_, err := s.db.Exec(`INSERT INTO pairings(user_code,device_code_hash,device_name,machine_name,user_name,pubkey,key_storage,app_version,ip,created_at,expires_at,state)
		VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`, p.UserCode, p.DeviceCodeHash, p.DeviceName, p.MachineName, p.UserName, p.PubKey, p.KeyStorage, p.AppVersion, p.IP,
		p.CreatedAt, p.ExpiresAt, p.State)
	return err
}

func (s *store) pairingByCode(code string) (*pairingRow, error) {
	return scanPairing(s.db.QueryRow(`SELECT `+pairingCols+` FROM pairings WHERE user_code=?`, code))
}

func (s *store) pairingByDeviceCode(hash string) (*pairingRow, error) {
	return scanPairing(s.db.QueryRow(`SELECT `+pairingCols+` FROM pairings WHERE device_code_hash=?`, hash))
}

func (s *store) pendingPairings(now int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM pairings WHERE state='pending' AND expires_at>?`, now).Scan(&n)
	return n, err
}

func (s *store) pendingWithKey(pub string, now int64) (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM pairings WHERE state='pending' AND expires_at>? AND pubkey=?`, now, pub).Scan(&n)
	return n, err
}

func (s *store) setPairingState(code, state, deviceID string) error {
	_, err := s.db.Exec(`UPDATE pairings SET state=?, device_id=? WHERE user_code=?`, state, deviceID, code)
	return err
}

func (s *store) setPairingPoll(code string, at int64) error {
	_, err := s.db.Exec(`UPDATE pairings SET last_poll_at=? WHERE user_code=?`, at, code)
	return err
}

func (s *store) prunePairings(now int64) {
	_, _ = s.db.Exec(`DELETE FROM pairings WHERE expires_at < ?`, now-24*3600*1000)
}

// ---- 裝置名冊 ----

type deviceRow struct {
	ID, Name, SignedName, MachineName, UserName, PubKey, KeyStorage, AppVersion string
	TokenHash, PrevTokenHash                                                    string
	PrevTokenExpires, TokenIssuedAt, CreatedAt, LastSeenAt, RevokedAt           int64
	RevokeReason                                                                string
	Removed                                                                     bool
	Policy, State                                                               string
}

const deviceCols = `id,name,signed_name,COALESCE(machine_name,''),COALESCE(user_name,''),pubkey,COALESCE(key_storage,''),COALESCE(app_version,''),
	COALESCE(token_hash,''),COALESCE(prev_token_hash,''),prev_token_expires,token_issued_at,created_at,last_seen_at,revoked_at,COALESCE(revoke_reason,''),
	removed,COALESCE(policy,''),COALESCE(state,'')`

func scanDevice(sc interface{ Scan(...any) error }) (*deviceRow, error) {
	var d deviceRow
	var removed int
	err := sc.Scan(&d.ID, &d.Name, &d.SignedName, &d.MachineName, &d.UserName, &d.PubKey, &d.KeyStorage, &d.AppVersion, &d.TokenHash, &d.PrevTokenHash,
		&d.PrevTokenExpires, &d.TokenIssuedAt, &d.CreatedAt, &d.LastSeenAt, &d.RevokedAt, &d.RevokeReason, &removed, &d.Policy, &d.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	d.Removed = removed != 0
	return &d, err
}

func (s *store) devices() ([]*deviceRow, error) {
	rows, err := s.db.Query(`SELECT ` + deviceCols + ` FROM devices WHERE removed=0 ORDER BY created_at`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*deviceRow
	for rows.Next() {
		d, err := scanDevice(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *store) device(id string) (*deviceRow, error) {
	return scanDevice(s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE id=?`, id))
}

func (s *store) deviceByToken(hash string, now int64) (*deviceRow, bool, error) {
	d, err := scanDevice(s.db.QueryRow(`SELECT `+deviceCols+` FROM devices WHERE token_hash=? OR (prev_token_hash=? AND prev_token_expires>?)`, hash, hash, now))
	if d == nil || err != nil {
		return nil, false, err
	}
	return d, d.TokenHash == hash, nil
}

func (s *store) deviceCount() (int, error) {
	var n int
	err := s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE removed=0`).Scan(&n)
	return n, err
}

func (s *store) pubkeyKnown(pub string) bool {
	var n int
	_ = s.db.QueryRow(`SELECT COUNT(*) FROM devices WHERE pubkey=?`, pub).Scan(&n)
	return n > 0
}

func (s *store) insertDevice(d deviceRow) error {
	_, err := s.db.Exec(`INSERT INTO devices(id,name,signed_name,machine_name,user_name,pubkey,key_storage,app_version,created_at) VALUES(?,?,?,?,?,?,?,?,?)`,
		d.ID, d.Name, d.SignedName, d.MachineName, d.UserName, d.PubKey, d.KeyStorage, d.AppVersion, d.CreatedAt)
	return err
}

func (s *store) setDeviceToken(id, hash, prevHash string, prevExpires, issuedAt int64) error {
	_, err := s.db.Exec(`UPDATE devices SET token_hash=?, prev_token_hash=?, prev_token_expires=?, token_issued_at=? WHERE id=?`,
		hash, prevHash, prevExpires, issuedAt, id)
	return err
}

func (s *store) setDeviceSeen(id string, at int64, appVersion, machine, user, policy string) error {
	_, err := s.db.Exec(`UPDATE devices SET last_seen_at=?, app_version=?, machine_name=?, user_name=?, policy=? WHERE id=?`, at, appVersion, machine, user, policy, id)
	return err
}

func (s *store) setDeviceLastSeen(id string, at int64) {
	_, _ = s.db.Exec(`UPDATE devices SET last_seen_at=? WHERE id=?`, at, id)
}

func (s *store) setDeviceState(id, state string) error {
	_, err := s.db.Exec(`UPDATE devices SET state=? WHERE id=?`, state, id)
	return err
}

func (s *store) renameDevice(id, name string) error {
	_, err := s.db.Exec(`UPDATE devices SET name=? WHERE id=?`, name, id)
	return err
}

func (s *store) revokeDevice(id, reason string, at int64) error {
	_, err := s.db.Exec(`UPDATE devices SET revoked_at=?, revoke_reason=?, token_hash=NULL, prev_token_hash=NULL WHERE id=? AND revoked_at=0`, at, reason, id)
	return err
}

// removeDevice：已撤銷的裝置從名冊拿掉，它擁有的對話與項目一起刪除；回刪掉的對話數
func (s *store) removeDevice(id string) (int, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM items WHERE conv_id IN (SELECT id FROM conversations WHERE device_id=?)`, id); err != nil {
		return 0, err
	}
	r, err := tx.Exec(`DELETE FROM conversations WHERE device_id=?`, id)
	if err != nil {
		return 0, err
	}
	n, _ := r.RowsAffected()
	if _, err := tx.Exec(`UPDATE devices SET removed=1, state=NULL WHERE id=?`, id); err != nil {
		return 0, err
	}
	return int(n), tx.Commit()
}

// ---- 對話 ----

type convRow struct {
	ID, DeviceID, LocalID      string
	Summary                    string
	Header, Composer, MetaHash string
	Unread                     bool
	ReceivedAt                 int64
}

func (s *store) conversations() ([]*convRow, error) {
	rows, err := s.db.Query(`SELECT id,device_id,local_id,summary,COALESCE(header,''),COALESCE(composer,''),COALESCE(meta_hash,''),unread,received_at FROM conversations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*convRow
	for rows.Next() {
		var c convRow
		var unread int
		if err := rows.Scan(&c.ID, &c.DeviceID, &c.LocalID, &c.Summary, &c.Header, &c.Composer, &c.MetaHash, &unread, &c.ReceivedAt); err != nil {
			return nil, err
		}
		c.Unread = unread != 0
		out = append(out, &c)
	}
	return out, rows.Err()
}

func (s *store) upsertConvSummary(c *convRow) error {
	_, err := s.db.Exec(`INSERT INTO conversations(id,device_id,local_id,summary,received_at) VALUES(?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET summary=excluded.summary, received_at=excluded.received_at`, c.ID, c.DeviceID, c.LocalID, c.Summary, c.ReceivedAt)
	return err
}

func (s *store) setConvMeta(id, header, composer, metaHash string) error {
	_, err := s.db.Exec(`UPDATE conversations SET header=?, composer=?, meta_hash=? WHERE id=?`, nullIfEmpty(header), nullIfEmpty(composer), metaHash, id)
	return err
}

func (s *store) setUnread(id string, unread bool) {
	_, _ = s.db.Exec(`UPDATE conversations SET unread=? WHERE id=?`, b2i(unread), id)
}

func (s *store) deleteConversation(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(`DELETE FROM items WHERE conv_id=?`, id); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM conversations WHERE id=?`, id); err != nil {
		return err
	}
	return tx.Commit()
}

type itemRow struct {
	ID   string
	Seq  int64
	Hash string
	JSON string
}

// applyItems 在一個交易裡套用一段 ConvSync：reset 先清空、再增修項目、刪掉 removed
func (s *store) applyItems(convID string, reset bool, items []itemRow, removed []string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if reset {
		if _, err := tx.Exec(`DELETE FROM items WHERE conv_id=?`, convID); err != nil {
			return err
		}
	}
	for _, it := range items {
		if _, err := tx.Exec(`INSERT INTO items(conv_id,item_id,seq,hash,json) VALUES(?,?,?,?,?)
			ON CONFLICT(conv_id,item_id) DO UPDATE SET seq=excluded.seq, hash=excluded.hash, json=excluded.json`, convID, it.ID, it.Seq, it.Hash, it.JSON); err != nil {
			return err
		}
	}
	for _, id := range removed {
		if _, err := tx.Exec(`DELETE FROM items WHERE conv_id=? AND item_id=?`, convID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// itemRefs 是對帳用的 (id, hash)，依 seq
func (s *store) itemRefs(convID string) ([]itemRow, error) {
	rows, err := s.db.Query(`SELECT item_id, seq, hash FROM items WHERE conv_id=? ORDER BY seq, item_id`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []itemRow
	for rows.Next() {
		var r itemRow
		if err := rows.Scan(&r.ID, &r.Seq, &r.Hash); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// lastItems：最後 limit 筆（依 seq），beforeSeq>0 時只取更早的；回傳依時間順序，另回還有沒有更早的
func (s *store) lastItems(convID string, beforeSeq int64, limit int) ([]itemRow, bool, error) {
	q := `SELECT item_id, seq, json FROM items WHERE conv_id=? ORDER BY seq DESC LIMIT ?`
	args := []any{convID, limit + 1}
	if beforeSeq > 0 {
		q = `SELECT item_id, seq, json FROM items WHERE conv_id=? AND seq<? ORDER BY seq DESC LIMIT ?`
		args = []any{convID, beforeSeq, limit + 1}
	}
	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []itemRow
	for rows.Next() {
		var r itemRow
		if err := rows.Scan(&r.ID, &r.Seq, &r.JSON); err != nil {
			return nil, false, err
		}
		out = append(out, r)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, more, rows.Err()
}

func (s *store) itemSeq(convID, itemID string) int64 {
	var seq int64
	_ = s.db.QueryRow(`SELECT seq FROM items WHERE conv_id=? AND item_id=?`, convID, itemID).Scan(&seq)
	return seq
}

func (s *store) item(convID, itemID string) string {
	var j string
	_ = s.db.QueryRow(`SELECT json FROM items WHERE conv_id=? AND item_id=?`, convID, itemID).Scan(&j)
	return j
}

// ---- 漫遊偏好（瀏覽器版的四個設定）----

func (s *store) prefs() map[string]json.RawMessage {
	out := map[string]json.RawMessage{}
	rows, err := s.db.Query(`SELECT key, value FROM prefs`)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var k, v string
		if rows.Scan(&k, &v) == nil {
			out[k] = json.RawMessage(v)
		}
	}
	return out
}

func (s *store) setPref(key string, value json.RawMessage) error {
	_, err := s.db.Exec(`INSERT INTO prefs(key,value) VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value=excluded.value`, key, string(value))
	return err
}

// ---- 稽核 ----

func (s *store) audit(actor, ip, action, target, outcome string, detail any) {
	var d string
	if detail != nil {
		b, _ := json.Marshal(detail)
		d = string(b)
	}
	_, _ = s.db.Exec(`INSERT INTO audit(at,actor,ip,action,target,outcome,detail) VALUES(?,?,?,?,?,?,?)`,
		time.Now().UnixMilli(), actor, ip, action, target, outcome, d)
}

type auditRow struct {
	Seq     int64           `json:"seq"`
	At      int64           `json:"at"`
	Actor   string          `json:"actor"`
	IP      string          `json:"ip"`
	Action  string          `json:"action"`
	Target  string          `json:"target"`
	Outcome string          `json:"outcome"`
	Detail  json.RawMessage `json:"detail,omitempty"`
}

func (s *store) auditList(limit int) ([]auditRow, error) {
	rows, err := s.db.Query(`SELECT seq,at,actor,COALESCE(ip,''),action,COALESCE(target,''),outcome,COALESCE(detail,'') FROM audit ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		var d string
		if err := rows.Scan(&r.Seq, &r.At, &r.Actor, &r.IP, &r.Action, &r.Target, &r.Outcome, &d); err != nil {
			return nil, err
		}
		if d != "" {
			r.Detail = json.RawMessage(d)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// backupTo 以 VACUUM INTO 做一份一致的快照（服務照常運作）
func (s *store) backupTo(ctx context.Context, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	_ = os.Remove(dst)
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return err
	}
	return os.Chmod(dst, 0o600)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}
