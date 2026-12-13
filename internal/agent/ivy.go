package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/kevinlincg/myriagent/internal/syncproto"
)

// Ivy 是固定的本機整合，不接受瀏覽器提供網址、連接埠或憑證。
const ivyBridgeURL = "http://127.0.0.1:8787/bridge/v1"

type ivyPolicy struct {
	Enabled bool `json:"enabled"`
	Control bool `json:"control"`
}

func ivyPolicyOf(root string) ivyPolicy {
	var p ivyPolicy
	b, e := os.ReadFile(filepath.Join(root, "integrations", "ivy.json"))
	if e == nil {
		if json.Unmarshal(b, &p) != nil {
			return ivyPolicy{}
		}
	}
	p.Control = p.Enabled && p.Control
	return p
}

// ivyRemotePolicy 是對 Ivy 唯一的政策例外；不放寬其他指令，也不接受其他電腦冒充擁有者。
func ivyRemotePolicy(root, name, issuer string, local syncLocal, tier syncproto.Tier) (bool, bool) {
	if name != "ivyRead" && name != "ivyAction" {
		return false, false
	}
	p := ivyPolicyOf(root)
	allowed := issuer == syncproto.IssuerBrowser && !local.Paused && !local.RemotePaused && p.Enabled && !tier.FullAccess
	if name == "ivyAction" {
		allowed = allowed && p.Control
	}
	return true, allowed
}

func init() {
	registerRemoteExec("ivyRead", nil, remoteIvy)
	registerRemoteExec("ivyAction", nil, remoteIvy)
	registerInitField("ivy", func(h *Hub, v *View) any { return ivyPolicyOf(h.root) })
	registerCommand("ivyConfigure", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		// 設定只能由這台的主視窗改，網頁遠端不列入指令型錄。
		if v.mode != "main" {
			return
		}
		enabled, eok := msg["enabled"].(bool)
		control, cok := msg["control"].(bool)
		if !eok || !cok {
			return
		}
		p := ivyPolicy{Enabled: enabled, Control: enabled && control}
		path := filepath.Join(h.root, "integrations", "ivy.json")
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			h.toastLevel(v, "無法儲存 Ivy 設定", "error")
			return
		}
		b, _ := json.Marshal(p)
		tmp := path + ".tmp"
		if err := os.WriteFile(tmp, b, 0600); err != nil {
			h.toastLevel(v, "無法儲存 Ivy 設定", "error")
			return
		}
		if err := os.Rename(tmp, path); err != nil {
			h.toastLevel(v, "無法儲存 Ivy 設定", "error")
			return
		}
		h.sendTo(v, map[string]any{"type": "ivyConfiguration", "capabilities": p})
	})
}

// 每個中樞有自己的 HTTP 用戶端；測試可替換傳輸，正式目標仍固定為本機。
var ivyClients sync.Map // *Hub → *http.Client

func ivyClientOf(h *Hub) *http.Client {
	v, _ := ivyClients.LoadOrStore(h, &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }})
	return v.(*http.Client)
}

type ivyBridgeRequest struct {
	RequestID string `json:"requestId"`
	Op        string `json:"op"`
	Actor     string `json:"actor"`
	Resource  any    `json:"resource,omitempty"`
	JobID     any    `json:"jobId,omitempty"`
	Days      any    `json:"days,omitempty"`
	Action    any    `json:"action,omitempty"`
	Body      any    `json:"body,omitempty"`
}
type ivyBridgeResponse struct {
	OK    bool            `json:"ok"`
	Data  json.RawMessage `json:"data"`
	Error string          `json:"error"`
	Msg   string          `json:"msg"`
}

// ivyNotSent 是在送出 HTTP 之前就失敗；這種情況能確定 Ivy 沒有收到操作。
type ivyNotSent string

func (e ivyNotSent) Error() string { return string(e) }

func ivyBridgeCall(ctx context.Context, root string, request ivyBridgeRequest, client *http.Client) (ivyBridgeResponse, error) {
	var result ivyBridgeResponse
	path := filepath.Join(root, "integrations", "ivy.token")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 {
		return result, ivyNotSent("Ivy 尚未設定本機橋接憑證")
	}
	token, err := os.ReadFile(path)
	if err != nil {
		return result, ivyNotSent("無法讀取 Ivy 本機橋接憑證")
	}
	secret := strings.TrimSpace(string(token))
	if len(secret) < 32 || len(secret) > 256 || strings.ContainsAny(secret, "\r\n\x00") {
		return result, ivyNotSent("Ivy 本機橋接憑證格式錯誤")
	}
	raw, err := json.Marshal(request)
	if err != nil {
		return result, ivyNotSent("Ivy 請求格式錯誤")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ivyBridgeURL, bytes.NewReader(raw))
	if err != nil {
		return result, err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return result, errors.New("無法連上 iMac 的 Ivy 本機服務；若剛才是操作，請先重新讀取任務狀態，不要重複送出")
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, syncproto.IvyMaxResponse+1))
	if err != nil || len(b) > syncproto.IvyMaxResponse {
		return result, errors.New("Ivy 回應超出上限或傳輸中斷，請縮小查詢範圍")
	}
	if resp.StatusCode != http.StatusOK {
		return result, errors.New("Ivy 橋接拒絕請求，請在 iMac 檢查整合設定")
	}
	if json.Unmarshal(b, &result) != nil || !json.Valid(result.Data) && result.OK {
		return result, errors.New("Ivy 回應格式錯誤")
	}
	return result, nil
}

func remoteIvy(r *syncRemote, cid string, cmd map[string]any, v *View) (string, string) {
	if !syncproto.CheckIvyTarget(cmd) {
		return syncproto.CodeInvalid, "Ivy 請求的工作編號或參數格式不對"
	}
	s := r.s
	s.mu.Lock()
	own := ""
	if s.cfg != nil {
		own = s.cfg.DeviceID
	}
	s.mu.Unlock()
	if str(cmd, "deviceId") != own {
		return syncproto.CodeInvalid, "Ivy 請求不是送給這台電腦"
	}
	name := str(cmd, "cmd")
	op, typ := "read", "ivyData"
	if name == "ivyAction" {
		op, typ = "action", "ivyResult"
	}
	requestID := str(cmd, "requestId")
	if requestID == "" {
		requestID = cid
	}
	request := ivyBridgeRequest{RequestID: requestID, Op: op, Actor: "hub-owner", Resource: cmd["resource"], JobID: cmd["jobId"], Days: cmd["days"], Action: cmd["action"], Body: cmd["body"]}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// 不走系統 proxy，不跟重新導向，也不允許服務要求讀另一個網址。
	client := ivyClientOf(s.h)
	response, err := ivyBridgeCall(ctx, s.root, request, client)
	if err != nil {
		var notSent ivyNotSent
		if errors.As(err, &notSent) {
			return syncproto.CodePolicy, err.Error()
		}
		if op == "action" {
			// 送出後的任何網路／回應錯誤，都不能宣稱沒有執行；也不能另開編號重送。
			s.h.mu.Lock()
			s.h.sendTo(v, map[string]any{"type": "ivyResult", "commandId": cid, "deviceId": own, "action": cmd["action"], "jobId": cmd["jobId"], "capabilities": ivyPolicyOf(s.root), "data": nil, "errorCode": "unknown", "error": "Ivy 操作結果尚未確認；請重新讀取任務與活動紀錄，不要直接重送。"})
			s.h.mu.Unlock()
			return "", ""
		}
		return syncproto.CodeConflict, err.Error()
	}
	out := map[string]any{"type": typ, "commandId": cid, "deviceId": own, "resource": cmd["resource"], "action": cmd["action"], "jobId": cmd["jobId"], "capabilities": ivyPolicyOf(s.root), "data": response.Data, "error": nil, "errorCode": nil}
	if !response.OK {
		out["error"] = "Ivy 沒有完成這個請求"
		out["errorCode"] = truncateRunes(response.Error, 80)
		if response.Msg != "" {
			out["error"] = truncateRunes(response.Msg, 1000)
		}
	}
	s.h.mu.Lock()
	s.h.sendTo(v, out)
	s.h.mu.Unlock()
	return "", ""
}
