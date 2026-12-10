package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kevinlincg/myriagent/internal/acp"
)

func TestACPHandoffRestoreCapability(t *testing.T) {
	for _, tc := range []struct {
		name string
		caps map[string]any
		want string
	}{
		{"無宣告", nil, ""},
		{"禁止載入", map[string]any{"loadSession": false}, ""},
		{"僅載入", map[string]any{"loadSession": true}, "session/load"},
		{"優先無重播續接", map[string]any{"loadSession": true, "sessionCapabilities": map[string]any{"resume": map[string]any{}}}, "session/resume"},
		{"不合格的續接宣告", map[string]any{"sessionCapabilities": map[string]any{"resume": false}}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := acpRestoreMethod(tc.caps); got != tc.want {
				t.Fatalf("恢復方法=%q，預期=%q", got, tc.want)
			}
		})
	}
}

func TestACPHandoffSameProfileOnly(t *testing.T) {
	for _, provider := range []string{"Antigravity", "Grok"} {
		t.Run(provider, func(t *testing.T) {
			home := t.TempDir()
			from := &Account{ID: "from", Provider: provider, ConfigDir: home}
			to := &Account{ID: "to", Provider: provider, ConfigDir: home}
			profile := home
			if provider == "Antigravity" {
				profile = agyConfigDir(home)
			}
			if err := os.MkdirAll(profile, 0o700); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(profile, "auth.json")
			if err := os.WriteFile(sentinel, []byte("不能搬移或更改的認證"), 0o600); err != nil {
				t.Fatal(err)
			}
			c := &Conv{Meta: ConvMeta{AccountID: from.ID, Provider: provider, SessionID: "native-session-1", SessionStarted: true}}
			if ok, err := prepareACPSameProviderResume(c, from, to); !ok || err != nil {
				t.Fatalf("同儲存區應可嘗試續接：%v %v", ok, err)
			}
			alias := filepath.Join(t.TempDir(), "same-profile")
			if err := os.Symlink(home, alias); err != nil {
				t.Fatal(err)
			}
			to.ConfigDir = alias
			if ok, err := prepareACPSameProviderResume(c, from, to); !ok || err != nil {
				t.Fatalf("指向同一儲存區的別名應可續接：%v %v", ok, err)
			}
			other := t.TempDir()
			if provider == "Antigravity" {
				if err := os.MkdirAll(agyConfigDir(other), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			to.ConfigDir = other
			if ok, err := prepareACPSameProviderResume(c, from, to); ok || err != nil {
				t.Fatalf("跨儲存區不可假裝已搬原生資料：%v %v", ok, err)
			}
			if got, _ := os.ReadFile(sentinel); string(got) != "不能搬移或更改的認證" {
				t.Fatal("更動了來源認證")
			}
			if c.Meta.SessionID != "native-session-1" || !c.Meta.SessionStarted {
				t.Fatal("準備函式不可偷偷更改 session")
			}
			to.ConfigDir = home
			c.running = true
			if ok, err := prepareACPSameProviderResume(c, from, to); ok || err == nil {
				t.Fatal("執行中的來源不能續接")
			}
			c.running, c.proc = false, &acpProc{}
			if ok, err := prepareACPSameProviderResume(c, from, to); ok || err == nil {
				t.Fatal("尚未清理的來源程序不能續接")
			}
			c.proc = nil
			c.Meta.SessionID = "../other"
			if ok, err := prepareACPSameProviderResume(c, from, to); ok || err == nil {
				t.Fatal("非法 session ID 不能續接")
			}
		})
	}
}

func TestACPHandoffLoadStillHandlesRequests(t *testing.T) {
	h, _ := newTestHub(t)
	c := &Conv{Meta: ConvMeta{ID: "acp-handoff-request", Provider: "Antigravity"}}
	c.init()
	p := &acpProc{fl: agyFlavor{}, loadingHistory: true, reqs: map[string]*acpReq{}}
	c.proc = p
	h.mu.Lock()
	h.convs[c.Meta.ID] = c
	h.mu.Unlock()
	defer func() { h.mu.Lock(); c.proc = nil; h.mu.Unlock() }()
	h.onAcpMessage(c.Meta.ID, p, &acp.Message{ID: json.RawMessage("7"), Method: "elicitation/create", Params: map[string]any{"message": "載入時需要使用者確認"}})
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(p.reqs) != 1 || len(c.Items) != 1 || c.Items[0].Kind != "Question" {
		t.Fatal("抑制歷史重播不能丟掉代理的新請求")
	}
}

func acpHandoffRestart(t *testing.T, h *Hub, id string) string {
	t.Helper()
	h.mu.Lock()
	c := h.convs[id]
	sid := c.Meta.SessionID
	p := c.acp()
	h.closeSession(c)
	h.mu.Unlock()
	if p != nil {
		select {
		case <-p.conn.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("來源程序未結束")
		}
	}
	return sid
}

func TestACPHandoffLoadDoesNotDuplicateHistory(t *testing.T) {
	for _, provider := range []string{"Antigravity", "Grok"} {
		t.Run(provider, func(t *testing.T) {
			t.Setenv("MYRIAGENT_FAKE_ACP_RESTORE", "load")
			h, tv, account, logFile := newACPTestHub(t, providerExecutables[provider], provider)
			id := tv.draftFor(account, "load-test")
			tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "保留原本的對話"})
			tv.wait("第一輪結束", turnEnded)
			sid := acpHandoffRestart(t, h, id)
			tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著做"})
			tv.wait("載入後接續", hasItem("Assistant", "收到：接著做（續接）"))
			tv.wait("接續輪結束", turnEnded)
			waitLog(t, logFile, "session/load", `"sessionId":"`+sid+`"`)
			for _, line := range fakeLog(logFile) {
				if strings.Contains(line, "session/resume") {
					t.Fatal("只宣告 loadSession 時不可呼叫 session/resume")
				}
			}
			h.mu.Lock()
			defer h.mu.Unlock()
			c := h.convs[id]
			if c.Meta.SessionID != sid || c.acp().loadingHistory {
				t.Fatal("未續接原 ID 或載入旗標未清除")
			}
			for _, item := range c.Items {
				if strings.Contains(item.Text+item.Title, "不應重複出現") {
					t.Fatal("載入時重播的歷史被重複加入 UI")
				}
			}
			found := false
			for _, command := range h.account(account).commands {
				found = found || command.Name == "loaded-command"
			}
			if !found {
				t.Fatal("載入期間不應誤擋可用指令更新")
			}
		})
	}
}

func TestACPHandoffUnsupportedRestoreFallsBack(t *testing.T) {
	for _, mode := range []string{"none", "refuse"} {
		for _, provider := range []string{"Antigravity", "Grok"} {
			t.Run(provider+"/"+mode, func(t *testing.T) {
				t.Setenv("MYRIAGENT_FAKE_ACP_RESTORE", mode)
				h, tv, account, logFile := newACPTestHub(t, providerExecutables[provider], provider)
				id := tv.draftFor(account, "unsupported-test")
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "保留交接資料"})
				tv.wait("第一輪結束", turnEnded)
				before := len(fakeLog(logFile))
				sid := acpHandoffRestart(t, h, id)
				tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": "接著做"})
				tv.wait("備援回覆", hasItem("Assistant", "接著做"))
				waitFor(t, "備援輪結束", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return !h.convs[id].running })
				newSession := false
				for _, line := range fakeLog(logFile)[before:] {
					newSession = newSession || strings.Contains(line, "session/new")
					if mode == "none" && (strings.Contains(line, "session/load") || strings.Contains(line, "session/resume")) {
						t.Fatal("沒有協商能力不能呼叫恢復方法")
					}
				}
				h.mu.Lock()
				defer h.mu.Unlock()
				if !newSession || h.convs[id].Meta.SessionID == sid {
					t.Fatal("不支援原生恢復時必須明確走新 session 交接路徑")
				}
			})
		}
	}
}
