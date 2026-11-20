package syncproto

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/net/idna"
)

// 遠端指令的信封（docs/sync-protocol.md 14.4）：瀏覽器只有擁有者的工作階段，沒有任何金鑰；伺服器檢查之後以**伺服器身分金鑰**
// 簽一個只對一台電腦、一條連線、一個指令有效的信封，電腦以配對時釘選的伺服器身分公鑰驗簽，再依自己的本機政策決定。
//   sig = Sign(伺服器身分私鑰, UTF-8("myriagent-hub-cmd-v1\n" + body))
// 簽的是 body 字串的原始位元組，驗完才解析，不需要 JSON 正規化。

const (
	EnvelopeVersion     = "myriagent-hub-cmd-v1"
	MaxEnvelopeBody     = 128 * 1024
	MaxLifetimeMs       = 60_000
	MaxNonDurableAgeMs  = 60_000
	NotBeforeLeewayMs   = 15_000
	MaxIssuerLabelRunes = 64
	IssuerBrowser       = "browser"
	IssuerDevice        = "device"
)

// 驗證失敗的步驟（只進遠端操作紀錄）
const (
	StepVersion   = "version"
	StepSize      = "size"
	StepSignature = "signature"
	StepParse     = "parse"
	StepAudience  = "aud"
	StepDevice    = "dev"
	StepConn      = "conn"
	StepCID       = "cid"
	StepTierRange = "tierRange"
	StepTime      = "time"
	StepIssuer    = "issuer"
	StepTarget    = "target"
)

// Envelope 是 CommandDelivery 帶的信封
type Envelope struct {
	V    string `json:"v"`
	Body string `json:"body"`
	Sig  string `json:"sig"`
}

// Issuer 是發起者（瀏覽器與作業系統，或另一台電腦的名稱）
type Issuer struct {
	Kind  string `json:"kind"`
	Label string `json:"label"`
}

// EnvelopeAuth 是發起的工作階段的驗證狀態
type EnvelopeAuth struct {
	UvAt            *int64 `json:"uvAt,omitempty"`
	DefaultPassword bool   `json:"defaultPassword"`
}

// EnvelopeBody 是信封的內容（鍵只有這 15 個；conv、epoch、auth.uvAt 可以省略）
type EnvelopeBody struct {
	Aud        string          `json:"aud"`
	CID        string          `json:"cid"`
	Dev        string          `json:"dev"`
	Conn       string          `json:"conn"`
	Conv       *string         `json:"conv,omitempty"`
	Epoch      *int64          `json:"epoch,omitempty"`
	Cmd        json.RawMessage `json:"cmd"`
	Tier       int             `json:"tier"`
	FullAccess bool            `json:"fullAccess"`
	Durable    bool            `json:"durable"`
	Created    int64           `json:"created"`
	Iat        int64           `json:"iat"`
	Exp        int64           `json:"exp"`
	Issuer     Issuer          `json:"issuer"`
	Auth       EnvelopeAuth    `json:"auth"`
}

// SerializeBody 依固定的鍵順序、不縮排（cmd 照原樣、先壓成一行）
func SerializeBody(b EnvelopeBody) (string, error) {
	var cmd bytes.Buffer
	if err := json.Compact(&cmd, b.Cmd); err != nil {
		return "", fmt.Errorf("cmd 不是 JSON：%w", err)
	}
	b.Cmd = cmd.Bytes()
	out, err := json.Marshal(b)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// EnvelopeSignedData 是實際簽章的位元組
func EnvelopeSignedData(body string) []byte { return []byte(EnvelopeVersion + "\n" + body) }

// SignEnvelope 以伺服器身分金鑰簽信封；body 超過 128 KB 或不是合格的 UTF-8 時不簽
func SignEnvelope(priv *ecdsa.PrivateKey, b EnvelopeBody) (Envelope, error) {
	body, err := SerializeBody(b)
	if err != nil {
		return Envelope{}, err
	}
	if len(body) > MaxEnvelopeBody || !utf8.ValidString(body) {
		return Envelope{}, errors.New("信封內容太大或不是合格的 UTF-8")
	}
	return Envelope{V: EnvelopeVersion, Body: body, Sig: Sign(priv, EnvelopeSignedData(body))}, nil
}

// EnvelopeTarget 是收到信封的這一端：配對的伺服器網址（已正規化）、自己的 deviceId、這條連線 Hello 回應的 nonceS
type EnvelopeTarget struct {
	Aud               string
	Dev               string
	Conn              string
	AcceptsDeviceKind bool
}

// Verdict 是驗證的結果：Step 為空＝合格；否則 Code 是給瀏覽器的代碼（invalid，時間的界線是 expired）
type Verdict struct {
	Step   string
	Code   string
	Detail string
	Body   *EnvelopeBody
	Digest string
}

// OK 是不是合格
func (v Verdict) OK() bool { return v.Step == "" }

func fail(step, code, detail string, body *EnvelopeBody) Verdict {
	v := Verdict{Step: step, Code: code, Detail: detail, Body: body}
	if body != nil {
		v.Digest = ContentDigest(*body)
	}
	return v
}

// VerifyEnvelope 依固定順序驗信封（先失敗的先回報）：版本、大小、簽章（釘選的伺服器身分公鑰）、嚴格解析、aud／dev／conn、
// cid、tier、時間（伺服器時間的界線；推算不可用時只收 stop）、issuer、cmd 與 conv 一致
func VerifyEnvelope(env *Envelope, commandID string, hub *ecdsa.PublicKey, t EnvelopeTarget, lower, upper int64, boundsOK bool) Verdict {
	if env == nil || env.V != EnvelopeVersion {
		return fail(StepVersion, "invalid", "版本不是 "+EnvelopeVersion, nil)
	}
	if len(env.Body) > MaxEnvelopeBody || !utf8.ValidString(env.Body) || strings.ContainsRune(env.Body, utf8.RuneError) {
		return fail(StepSize, "invalid", "body 超過 128 KB 或不是合格的 UTF-8", nil)
	}
	if !Verify(hub, EnvelopeSignedData(env.Body), env.Sig) {
		return fail(StepSignature, "invalid", "簽章驗不過", nil)
	}
	body, err := parseBody(env.Body)
	if err != nil {
		return fail(StepParse, "invalid", err.Error(), nil)
	}
	if body.Aud != t.Aud {
		return fail(StepAudience, "invalid", "aud 不是這台配對的伺服器", body)
	}
	if body.Dev != t.Dev {
		return fail(StepDevice, "invalid", "dev 不是這台", body)
	}
	if t.Conn == "" || body.Conn != t.Conn {
		return fail(StepConn, "invalid", "conn 不是收到它的這條連線", body)
	}
	if !IsULID(body.CID) || body.CID != commandID {
		return fail(StepCID, "invalid", "cid 不是 ULID 或與外層的 commandId 不同", body)
	}
	if body.Tier < 0 || body.Tier > 2 {
		return fail(StepTierRange, "invalid", "tier 不在 0～2", body)
	}
	name := cmdName(body.Cmd)
	if code, detail := checkTime(body, name, lower, upper, boundsOK); code != "" {
		return fail(StepTime, code, detail, body)
	}
	if !(body.Issuer.Kind == IssuerBrowser || (t.AcceptsDeviceKind && body.Issuer.Kind == IssuerDevice)) {
		return fail(StepIssuer, "invalid", "issuer.kind 不是這條連線接受的種類", body)
	}
	if !IsValidIssuerLabel(body.Issuer.Label) {
		return fail(StepIssuer, "invalid", "issuer.label 太長或有控制、格式字元", body)
	}
	if mismatch := checkTarget(body); mismatch != "" {
		return fail(StepTarget, "invalid", mismatch, body)
	}
	return Verdict{Body: body, Digest: ContentDigest(*body)}
}

func checkTime(b *EnvelopeBody, name string, lower, upper int64, boundsOK bool) (string, string) {
	if b.Exp-b.Iat < 0 || b.Exp-b.Iat > MaxLifetimeMs {
		return "invalid", "exp − iat 不在 0～60 秒"
	}
	if b.Iat < b.Created {
		return "invalid", "iat 早於 created"
	}
	if b.Durable {
		return "invalid", "這個指令不能 durable"
	}
	if b.Exp > b.Created+MaxNonDurableAgeMs {
		return "invalid", "非 durable 的 exp 晚於 created＋60 秒"
	}
	if !boundsOK {
		if name == "stop" {
			return "", ""
		}
		return "expired", "伺服器時間推算不可用"
	}
	if upper > b.Exp {
		return "expired", "已過期（伺服器時間的上界晚於 exp）"
	}
	if b.Iat > lower+NotBeforeLeewayMs {
		return "expired", "還沒生效（iat 晚於伺服器時間的下界＋15 秒）"
	}
	return "", ""
}

// checkTarget：conv 與 epoch 一起帶或一起省略；有 conv 時 cmd.conversationId 要等於它、沒有時 cmd 不能有 conversationId；
// cmd.deviceId 有帶時要等於 dev
func checkTarget(b *EnvelopeBody) string {
	if (b.Conv == nil) != (b.Epoch == nil) {
		return "conv 與 epoch 要一起帶或一起省略"
	}
	var cmd map[string]any
	if json.Unmarshal(b.Cmd, &cmd) != nil || cmd == nil {
		return "cmd 不是物件"
	}
	if _, ok := cmd["cmd"].(string); !ok {
		return "cmd 沒有名稱"
	}
	cid, hasCid := cmd["conversationId"]
	if b.Conv != nil {
		if !IsConversationID(*b.Conv) || *b.Epoch < 1 {
			return "conv 不是對話 id 或 epoch 小於 1"
		}
		if s, ok := cid.(string); !ok || s != *b.Conv {
			return "cmd.conversationId 與 conv 不同"
		}
	} else if hasCid {
		return "沒有 conv 卻帶了 cmd.conversationId"
	}
	if d, ok := cmd["deviceId"]; ok {
		if s, ok := d.(string); !ok || s != b.Dev {
			return "cmd.deviceId 與 dev 不同"
		}
	}
	return ""
}

func cmdName(raw json.RawMessage) string {
	var m struct {
		Cmd string `json:"cmd"`
	}
	_ = json.Unmarshal(raw, &m)
	return m.Cmd
}

// IsValidIssuerLabel：合格的 UTF-8、≤64 個字元，沒有 Cc、Cf、Zl、Zp 類的字元（空字串可以）
func IsValidIssuerLabel(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxIssuerLabelRunes {
		return false
	}
	for _, r := range s {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) || r == utf8.RuneError {
			return false
		}
	}
	return true
}

var envelopeKeys = map[string]bool{"aud": true, "cid": true, "dev": true, "conn": true, "conv": true, "epoch": true, "cmd": true,
	"tier": true, "fullAccess": true, "durable": true, "created": true, "iat": true, "exp": true, "issuer": true, "auth": true}

// parseBody 嚴格解析：重複的鍵（含巢狀）、結尾多餘的內容、深度超過 32 一律拒絕；鍵只收那 15 個，型別照 EnvelopeBody；數字一律是整數
func parseBody(s string) (*EnvelopeBody, error) {
	if err := StrictJSON([]byte(s), 32); err != nil {
		return nil, err
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &top); err != nil || top == nil {
		return nil, errors.New("body 不是物件")
	}
	for k := range top {
		if !envelopeKeys[k] {
			return nil, fmt.Errorf("不認得的鍵 %q", k)
		}
	}
	for _, k := range []string{"aud", "cid", "dev", "conn", "cmd", "tier", "fullAccess", "durable", "created", "iat", "exp", "issuer", "auth"} {
		if v, ok := top[k]; !ok || string(v) == "null" {
			return nil, fmt.Errorf("缺少 %s", k)
		}
	}
	b := &EnvelopeBody{}
	var err error
	str := func(k string) string {
		var x string
		if e := json.Unmarshal(top[k], &x); e != nil {
			err = fmt.Errorf("%s 不是字串", k)
		}
		return x
	}
	integer := func(raw json.RawMessage, k string) int64 {
		n, e := strictInt(raw)
		if e != nil {
			err = fmt.Errorf("%s 不是整數", k)
		}
		return n
	}
	boolean := func(raw json.RawMessage, k string) bool {
		var x bool
		if e := json.Unmarshal(raw, &x); e != nil {
			err = fmt.Errorf("%s 不是布林", k)
		}
		return x
	}
	b.Aud, b.CID, b.Dev, b.Conn = str("aud"), str("cid"), str("dev"), str("conn")
	if v, ok := top["conv"]; ok && string(v) != "null" {
		s := str("conv")
		b.Conv = &s
	}
	if v, ok := top["epoch"]; ok && string(v) != "null" {
		n := integer(v, "epoch")
		b.Epoch = &n
	}
	if !bytes.HasPrefix(bytes.TrimSpace(top["cmd"]), []byte("{")) {
		return nil, errors.New("cmd 不是物件")
	}
	b.Cmd = top["cmd"]
	tier := integer(top["tier"], "tier")
	if tier < -1<<31 || tier > 1<<31-1 {
		return nil, errors.New("tier 超出範圍")
	}
	b.Tier = int(tier)
	b.FullAccess = boolean(top["fullAccess"], "fullAccess")
	b.Durable = boolean(top["durable"], "durable")
	b.Created = integer(top["created"], "created")
	b.Iat = integer(top["iat"], "iat")
	b.Exp = integer(top["exp"], "exp")
	var issuer map[string]json.RawMessage
	if json.Unmarshal(top["issuer"], &issuer) != nil || len(issuer) != 2 {
		return nil, errors.New("issuer 要正好是 {kind, label}")
	}
	if json.Unmarshal(issuer["kind"], &b.Issuer.Kind) != nil || json.Unmarshal(issuer["label"], &b.Issuer.Label) != nil {
		return nil, errors.New("issuer 的欄位不是字串")
	}
	var auth map[string]json.RawMessage
	if json.Unmarshal(top["auth"], &auth) != nil {
		return nil, errors.New("auth 不是物件")
	}
	for k := range auth {
		if k != "uvAt" && k != "defaultPassword" {
			return nil, errors.New("auth 只能有 uvAt、defaultPassword")
		}
	}
	dp, ok := auth["defaultPassword"]
	if !ok {
		return nil, errors.New("auth 缺少 defaultPassword")
	}
	b.Auth.DefaultPassword = boolean(dp, "auth.defaultPassword")
	if v, ok := auth["uvAt"]; ok && string(v) != "null" {
		n := integer(v, "auth.uvAt")
		b.Auth.UvAt = &n
	}
	if err != nil {
		return nil, err
	}
	return b, nil
}

func strictInt(raw json.RawMessage) (int64, error) {
	t := strings.TrimSpace(string(raw))
	if t == "" || strings.ContainsAny(t, ".eE") {
		return 0, errors.New("不是整數")
	}
	return strconv.ParseInt(t, 10, 64)
}

// StrictJSON 檢查一段 JSON：只有一個值、沒有重複的鍵（含巢狀）、深度不超過 maxDepth（ConversationEventRules.TryParseStrict）
func StrictJSON(b []byte, maxDepth int) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	type frame struct {
		obj    bool
		keys   map[string]bool
		expKey bool
	}
	var stack []*frame
	values := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return errors.New("JSON 格式錯誤")
		}
		var top *frame
		if len(stack) > 0 {
			top = stack[len(stack)-1]
		}
		if d, ok := tok.(json.Delim); ok {
			switch d {
			case '{', '[':
				if top == nil {
					values++
				} else if top.obj {
					top.expKey = true
				}
				if len(stack)+1 > maxDepth {
					return errors.New("巢狀太深")
				}
				stack = append(stack, &frame{obj: d == '{', keys: map[string]bool{}, expKey: true})
			case '}', ']':
				stack = stack[:len(stack)-1]
			}
			continue
		}
		if top == nil {
			values++
			continue
		}
		if top.obj && top.expKey {
			k, _ := tok.(string)
			if top.keys[k] {
				return fmt.Errorf("重複的鍵 %q", k)
			}
			top.keys[k] = true
			top.expKey = false
			continue
		}
		if top.obj {
			top.expKey = true
		}
	}
	if values != 1 || len(stack) != 0 {
		return errors.New("JSON 要正好一個值")
	}
	return nil
}

// ContentDigest：不隨重簽改變的欄位（aud、cid、dev、conv、epoch、cmd、tier、fullAccess、durable、created、issuer、auth）
// 依序組成 JSON 陣列後取 SHA-256（64 個小寫十六進位）；conn、iat、exp 不在裡面
func ContentDigest(b EnvelopeBody) string {
	var cmd bytes.Buffer
	if json.Compact(&cmd, b.Cmd) != nil {
		cmd.Reset()
		cmd.WriteString("null")
	}
	arr := []any{b.Aud, b.CID, b.Dev, b.Conv, b.Epoch, json.RawMessage(cmd.Bytes()), b.Tier, b.FullAccess, b.Durable, b.Created,
		map[string]any{"kind": b.Issuer.Kind, "label": b.Issuer.Label}, nil}
	// auth 照 {uvAt, defaultPassword} 的順序（map 會排序成同樣的順序：defaultPassword 在前，所以手動組）
	auth := fmt.Sprintf(`{"uvAt":%s,"defaultPassword":%t}`, jsonOrNull(b.Auth.UvAt), b.Auth.DefaultPassword)
	arr[len(arr)-1] = json.RawMessage(auth)
	issuer, _ := json.Marshal(struct {
		Kind  string `json:"kind"`
		Label string `json:"label"`
	}{b.Issuer.Kind, b.Issuer.Label})
	arr[10] = json.RawMessage(issuer)
	out, _ := json.Marshal(arr)
	sum := sha256.Sum256(out)
	return hex.EncodeToString(sum[:])
}

func jsonOrNull(p *int64) string {
	if p == nil {
		return "null"
	}
	return strconv.FormatInt(*p, 10)
}

// NormalizeOrigin：scheme 與主機小寫、預設埠省略、IDN 轉成 punycode、不帶路徑（HostingRules.NormalizeOrigin）；
// 信封的 aud 與電腦記下的伺服器網址都以它正規化後比對
func NormalizeOrigin(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", errors.New("網址要是 https")
	}
	if u.User != nil || u.Hostname() == "" {
		return "", errors.New("網址不合格")
	}
	host, err := idna.Lookup.ToASCII(strings.ToLower(u.Hostname()))
	if err != nil {
		return "", err
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		host += ":" + port
	}
	return scheme + "://" + host, nil
}
