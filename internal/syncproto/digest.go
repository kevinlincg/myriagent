package syncproto

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"strings"
)

// 卡片摘要 rd1（RequestDigestRules，docs/sync-protocol.md 14.5）：遠端回應核准卡、問卷與計畫確認卡時必須帶卡片的摘要，
// 電腦以目前的卡片重算，不同就回 stale（卡片已被處理或內容變了）。每個值編成「UTF-8 位元組數:值」，null 編成「-:」。

// DigestDiffLine 是差異的一行
type DigestDiffLine struct{ T, S string }

// DigestOption 是問卷的一個選項
type DigestOption struct {
	Label, Description string
	Preview            *string
}

// DigestQuestion 是問卷的一題
type DigestQuestion struct {
	ID, Header, Text          string
	Multi, AllowOther, Secret bool
	Options                   []DigestOption
}

// DigestInput 是算摘要用的卡片內容（RequestKey 只在擁有者電腦的記憶體裡：CLI 的請求 id）
type DigestInput struct {
	Kind, ToolName, ToolKind, Title, Text, Detail, FilePath string
	CanAllowForSession                                      bool
	AllowSessionLabel                                       string
	RequestKey                                              string
	Diff                                                    []DigestDiffLine
	Questions                                               []DigestQuestion
}

// RequestDigest 回 rd1:＋64 個小寫十六進位；RequestKey 是空的（卡片不在等待）回空字串
func RequestDigest(in DigestInput) string {
	if in.RequestKey == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("rd1\n")
	put := func(s string) { b.WriteString(strconv.Itoa(len(s)) + ":" + s) }
	putB := func(v bool) { put(strconv.FormatBool(v)) }
	put(in.Kind)
	put(in.ToolName)
	put(in.ToolKind)
	put(in.Title)
	put(in.Text)
	put(in.Detail)
	put(in.FilePath)
	putB(in.CanAllowForSession)
	put(in.AllowSessionLabel)
	put(in.RequestKey)
	if in.Diff == nil {
		b.WriteString("-:")
	} else {
		put(strconv.Itoa(len(in.Diff)))
		for _, d := range in.Diff {
			put(d.T)
			put(d.S)
		}
	}
	if in.Questions == nil {
		b.WriteString("-:")
	} else {
		put(strconv.Itoa(len(in.Questions)))
		for _, q := range in.Questions {
			put(q.ID)
			put(q.Header)
			put(q.Text)
			putB(q.Multi)
			putB(q.AllowOther)
			putB(q.Secret)
			put(strconv.Itoa(len(q.Options)))
			for _, o := range q.Options {
				put(o.Label)
				put(o.Description)
				if o.Preview == nil {
					b.WriteString("-:")
				} else {
					put(*o.Preview)
				}
			}
		}
	}
	sum := sha256.Sum256([]byte(b.String()))
	return "rd1:" + hex.EncodeToString(sum[:])
}

// DigestMatches 以固定時間比較；遠端帶來的是空的一律不符
func DigestMatches(current, remote string) bool {
	if current == "" || remote == "" {
		return false
	}
	return hmac.Equal([]byte(current), []byte(remote))
}

// ---- 對話內容的摘要（Go 版自己的對帳：重連時只重送內容不同的對話）----

// HashBytes：一段內容的 SHA-256（十六進位）
func HashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// ItemRef 是對帳用的一筆項目（id 與內容的雜湊，依 seq 排好）
type ItemRef struct {
	ID   string
	Hash string
}

// ConvDigest：標頭＋輸入區的雜湊與每筆項目（依 seq）的 id:雜湊 串起來的 SHA-256。電腦與伺服器各自以自己手上的內容算，
// 相同＝伺服器的副本和電腦一樣，不必重送
func ConvDigest(metaHash string, items []ItemRef) string {
	var b strings.Builder
	b.WriteString("m:" + metaHash + "\n")
	for _, it := range items {
		b.WriteString(it.ID + ":" + it.Hash + "\n")
	}
	return HashBytes([]byte(b.String()))
}

// MetaHash：標頭與輸入區（兩段 JSON）合起來的雜湊
func MetaHash(header, composer []byte) string {
	return HashBytes(append(append(append([]byte{}, header...), '\n'), composer...))
}
