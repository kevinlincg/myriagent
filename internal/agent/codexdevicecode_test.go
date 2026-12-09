package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

var deviceNow = time.UnixMilli(1_800_000_000_000)

func goodStart() map[string]any {
	return map[string]any{"type": "chatgptDeviceCode", "loginId": "0a1b-2c3d.e_f", "userCode": "ABCD-EFGH2", "verificationUrl": "https://auth.openai.com/codex/device"}
}

func TestParseDeviceCodeStart(t *testing.T) {
	c := parseDeviceCodeStart(goodStart(), deviceNow)
	if c == nil || c.userCode != "ABCD-EFGH2" || c.verifyURL != "https://auth.openai.com/codex/device" || c.expiresAt != deviceNow.UnixMilli()+15*60*1000 {
		t.Fatalf("%+v", c)
	}
	mod := func(f func(m map[string]any)) map[string]any { m := goodStart(); f(m); return m }
	bad := map[string]map[string]any{
		"nil":         nil,
		"type 不對":     mod(func(m map[string]any) { m["type"] = "chatgpt" }),
		"type 不是字串":   mod(func(m map[string]any) { m["type"] = 3.0 }),
		"沒有 loginId":  mod(func(m map[string]any) { delete(m, "loginId") }),
		"loginId 有空白": mod(func(m map[string]any) { m["loginId"] = "a b" }),
		"loginId 太長":  mod(func(m map[string]any) { m["loginId"] = strings.Repeat("a", 129) }),
		"驗證碼小寫":       mod(func(m map[string]any) { m["userCode"] = "abcd-efgh" }),
		"驗證碼太短":       mod(func(m map[string]any) { m["userCode"] = "AB-" }),
		"驗證碼不是字串":     mod(func(m map[string]any) { m["userCode"] = 1234.0 }),
		"網址主機不對":      mod(func(m map[string]any) { m["verificationUrl"] = "https://evil.example/device" }),
		"網址像但不是":      mod(func(m map[string]any) { m["verificationUrl"] = "https://auth.openai.com.evil.example/" }),
		"網址 http":     mod(func(m map[string]any) { m["verificationUrl"] = "http://auth.openai.com/x" }),
		"網址帶帳密":       mod(func(m map[string]any) { m["verificationUrl"] = "https://u:p@auth.openai.com/x" }),
		"網址非預設埠":      mod(func(m map[string]any) { m["verificationUrl"] = "https://auth.openai.com:8443/x" }),
		"網址有空白":       mod(func(m map[string]any) { m["verificationUrl"] = "https://auth.openai.com/a b" }),
		"網址有非 ASCII":  mod(func(m map[string]any) { m["verificationUrl"] = "https://auth.openai.com/é" }),
		"網址太長":        mod(func(m map[string]any) { m["verificationUrl"] = "https://auth.openai.com/" + strings.Repeat("a", 2100) }),
		"已經過期":        mod(func(m map[string]any) { m["expiresAt"] = float64(deviceNow.UnixMilli() - 1000) }),
	}
	for name, m := range bad {
		if parseDeviceCodeStart(m, deviceNow) != nil {
			t.Errorf("%s 應該不合格", name)
		}
	}
	// 有明確的 verificationUrl 欄位就不看 verificationUri；沒有才看
	m := mod(func(m map[string]any) {
		delete(m, "verificationUrl")
		m["verificationUri"] = "HTTPS://AUTH.OPENAI.COM/device"
		delete(m, "type")
	})
	if parseDeviceCodeStart(m, deviceNow) == nil {
		t.Error("verificationUri、大寫主機、沒有 type 都該收")
	}
	m = mod(func(m map[string]any) {
		m["verificationUri"] = "https://auth.openai.com/ok"
		m["verificationUrl"] = "https://evil.example/"
	})
	if parseDeviceCodeStart(m, deviceNow) != nil {
		t.Error("verificationUrl 不合格不能退到 verificationUri")
	}
}

func TestDeviceCodeExpiresAt(t *testing.T) {
	now := deviceNow.UnixMilli()
	p := func(n int64) *int64 { return &n }
	max15 := now + 15*60*1000
	cases := []struct {
		name   string
		at, in *int64
		want   int64
	}{
		{"都沒有", nil, nil, max15},
		{"毫秒的絕對時間較早", p(now + 60_000), nil, now + 60_000},
		{"秒的時間戳記", p((now + 90_000) / 1000), nil, ((now + 90_000) / 1000) * 1000},
		{"比 15 分鐘晚就取 15 分鐘", p(now + 3_600_000), nil, max15},
		{"相對秒數", nil, p(120), now + 120_000},
		{"兩個取較早", p(now + 300_000), p(60), now + 60_000},
		{"0 與負數不採用", p(0), p(-5), max15},
		{"超過 9999 年不採用", p(deviceCodeMaxUnixMs + 1), nil, max15},
		{"已過期照實回", p(now - 5000), nil, now - 5000},
	}
	for _, c := range cases {
		if got := deviceCodeExpiresAt(deviceNow, c.at, c.in); got != c.want {
			t.Errorf("%s：%d，要 %d", c.name, got, c.want)
		}
	}
}

func TestDeviceCodeProgressRedactAndFields(t *testing.T) {
	c := parseDeviceCodeStart(goodStart(), deviceNow)
	if got := deviceCodeProgress(c, deviceNow); got != "請在手機或其他電腦打開 https://auth.openai.com/codex/device，輸入驗證碼 ABCD-EFGH2（15 分鐘內有效）" {
		t.Fatal(got)
	}
	if got := deviceCodeProgress(c, deviceNow.Add(14*time.Minute+59*time.Second+500*time.Millisecond)); !strings.Contains(got, "（1 分鐘內有效）") {
		t.Fatalf("最少 1 分鐘：%s", got)
	}
	if got := deviceCodeProgress(c, deviceNow.Add(5*time.Minute+time.Second)); !strings.Contains(got, "（10 分鐘內有效）") {
		t.Fatalf("無條件進位：%s", got)
	}
	red := redactDeviceCode("bad abcd-efgh2 and 0A1B-2C3D.E_F!", c)
	if strings.Contains(strings.ToLower(red), "abcd") || strings.Contains(strings.ToLower(red), "0a1b") || red != "bad [已遮蔽] and [已遮蔽]!" {
		t.Fatalf("沒遮乾淨：%q", red)
	}
	if redactDeviceCode("   ", c) != "" || len([]rune(redactDeviceCode(strings.Repeat("字", 400), c))) != 300 {
		t.Fatal("空白與長度上限")
	}
	names := fieldNames(map[string]any{"b": 1, "a": 2, strings.Repeat("x", 100): 3})
	if len(names) != 3 || names[0] != "a" || len([]rune(names[2])) != 64 {
		t.Fatalf("%v", names)
	}
	if isAllowedClaudeLoginURL("https://claude.ai/oauth/authorize?x=1") != true || isAllowedClaudeLoginURL("https://claude.ai.evil.com/") || isAllowedClaudeLoginURL("http://claude.ai/") ||
		isAllowedClaudeLoginURL("https://auth.openai.com/") || !isAllowedClaudeLoginURL("https://claude.com/x") {
		t.Fatal("Claude 登入網址白名單")
	}
}

func deviceSpec(login bool, fail string, start map[string]any) fakeSpec {
	account := map[string]any{"account": nil} // 沒有登入成功（CodexLogin 為假）時，登入後重新檢查看到的是未登入
	if login {
		account = map[string]any{"account": map[string]any{"type": "chatgpt", "email": "d@x.com", "planType": "plus"}}
	}
	return fakeSpec{
		CodexAccount:     account,
		CodexLimits:      map[string]any{"rateLimits": map[string]any{"limitId": "codex", "primary": map[string]any{"usedPercent": 1.0, "windowDurationMins": 10080.0}}},
		CodexLogin:       login,
		CodexDeviceStart: start,
		CodexDeviceFail:  fail,
	}
}

// 新帳戶先登入一次讓它進入已知狀態太複雜：直接加一個還沒登入的隔離 Codex 帳戶（不經 accountAdd 的登入）
func newDeviceEnv(t *testing.T, s fakeSpec) (*acctEnv, string) {
	withProviders(t, "Codex")
	e := newAcctEnv(t, s, nil)
	e.h.mu.Lock()
	a := &Account{ID: "acct_dev", Provider: "Codex", Label: "裝置碼", Color: "#4FA3F7", ConfigDir: e.home + "/codexdev", status: "notLoggedIn", CreatedAt: nowMs()}
	e.h.accounts = append(e.h.accounts, a)
	e.h.mu.Unlock()
	return e, a.ID
}

func TestDeviceCodeLoginSuccess(t *testing.T) {
	e, id := newDeviceEnv(t, deviceSpec(true, "", goodStart()))
	if v := e.view(id); !v.DeviceCodeLogin {
		t.Fatal("隔離的 Codex 帳戶要有裝置碼登入的選項")
	}
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id, "method": "deviceCode"})
	prog := e.tv.wait("帶驗證碼的進度", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["accountId"] == id && m["deviceCode"] != nil
	})
	dc := prog["deviceCode"].(map[string]any)
	if dc["userCode"] != "ABCD-EFGH2" || dc["verificationUrl"] != "https://auth.openai.com/codex/device" || dc["expiresAt"] == nil || dc["loginId"] != nil ||
		prog["done"] != false || !strings.Contains(prog["message"].(string), "ABCD-EFGH2") || strings.Contains(prog["message"].(string), "0a1b") {
		t.Fatalf("進度：%v", prog)
	}
	done := e.tv.wait("完成", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["done"] == true })
	if done["success"] != true || done["deviceCode"] != nil {
		t.Fatalf("完成：%v", done)
	}
	e.mu.Lock()
	browsed := len(e.browsed)
	e.mu.Unlock()
	if browsed != 0 {
		t.Fatal("裝置碼登入不開瀏覽器")
	}
	if len(e.called("rpc account/login/cancel")) != 0 {
		t.Fatal("成功不該取消")
	}
	e.h.mu.Lock()
	stale := e.h.account(id).rt.deviceCode
	e.h.mu.Unlock()
	if stale != nil {
		t.Fatal("結束後要清掉驗證碼")
	}
}

func TestDeviceCodeLoginFailureMessages(t *testing.T) {
	// 使用者沒開啟裝置碼登入：Codex 回失敗，不退回一般登入（沒有開瀏覽器）
	e, id := newDeviceEnv(t, deviceSpec(false, "device code login is disabled for ABCD-EFGH2", goodStart()))
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id, "method": "deviceCode"})
	e.tv.wait("失敗說明", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["done"] == false && strings.Contains(m["message"].(string), "ChatGPT 的安全性設定開啟裝置碼登入") && !strings.Contains(m["message"].(string), "ABCD")
	})
	e.tv.wait("結束", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["done"] == true && m["success"] == false
	})
	e.mu.Lock()
	browsed := len(e.browsed)
	e.mu.Unlock()
	if browsed != 0 {
		t.Fatal("不退回一般登入")
	}

	// 舊版 Codex 不認得 chatgptDeviceCode
	e2, id2 := newDeviceEnv(t, deviceSpec(false, "", nil))
	e2.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id2, "method": "deviceCode"})
	e2.tv.wait("不支援", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && strings.Contains(m["message"].(string), "不支援裝置碼登入")
	})
	e2.tv.wait("結束", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["done"] == true && m["success"] == false
	})
}

func TestDeviceCodeLoginRejectsUntrustedResponse(t *testing.T) {
	bad := goodStart()
	bad["verificationUrl"] = "https://evil.example/device"
	e, id := newDeviceEnv(t, deviceSpec(false, "", bad))
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id, "method": "deviceCode"})
	e.tv.wait("不合格", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && strings.Contains(m["message"].(string), "不合格，已取消")
	})
	done := e.tv.wait("結束", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["done"] == true })
	if done["success"] == true {
		t.Fatal("不合格的回應不可能登入成功")
	}
	e.tv.mu.Lock()
	defer e.tv.mu.Unlock()
	for _, m := range e.tv.msgs {
		if m["type"] == "accountLogin" && (m["deviceCode"] != nil || strings.Contains(m["message"].(string), "evil.example") || strings.Contains(m["message"].(string), "ABCD-EFGH2")) {
			t.Fatalf("不能顯示不合格回應的驗證碼或網址：%v", m)
		}
	}
	if len(e.called("rpc account/login/cancel")) != 1 {
		t.Fatalf("有 loginId 要請 app-server 取消：%v", e.calls())
	}
}

func TestDeviceCodeLoginExpiresAndCancels(t *testing.T) {
	// 驗證碼 1 秒後到期：送 account/login/cancel、說明到期
	short := goodStart()
	short["expiresIn"] = 1.0
	e, id := newDeviceEnv(t, deviceSpec(false, "", short))
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id, "method": "deviceCode"})
	e.tv.wait("到期", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && strings.Contains(m["message"].(string), "驗證碼已過期")
	})
	e.tv.wait("結束", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["done"] == true && m["success"] == false
	})
	if len(e.called("rpc account/login/cancel")) != 1 {
		t.Fatalf("到期要撤回：%v", e.calls())
	}

	// 使用者取消：撤回、訊息是「已取消登入」
	e2, id2 := newDeviceEnv(t, deviceSpec(false, "", goodStart()))
	e2.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id2, "method": "deviceCode"})
	e2.tv.wait("驗證碼", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["deviceCode"] != nil })
	// 忙碌中不再有裝置碼選項
	if v := e2.view(id2); v.DeviceCodeLogin || !v.LoginBusy {
		t.Fatalf("登入中：%+v", v)
	}
	e2.tv.send(map[string]any{"cmd": "accountLoginCancel", "accountId": id2})
	e2.tv.wait("已取消", func(m map[string]any) bool {
		return m["type"] == "accountLogin" && m["message"] == "已取消登入" && m["done"] == true
	})
	if len(e2.called("rpc account/login/cancel")) != 1 {
		t.Fatalf("取消要撤回：%v", e2.calls())
	}
}

func TestDeviceCodeRefusals(t *testing.T) {
	// 已登入的系統預設 Codex 帳戶：說明原因、不起 app-server
	withProviders(t, "Codex")
	e := newAcctEnv(t, deviceSpec(true, "", goodStart()), nil)
	e.refresh("local-codex", true, reasonManual)
	if v := e.view("local-codex"); v.Status != "ready" || v.DeviceCodeLogin {
		t.Fatalf("已登入的預設帳戶不提供裝置碼：%+v", v)
	}
	before := len(e.called("app-server"))
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": "local-codex", "method": "deviceCode"})
	m := e.tv.wait("拒絕", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["done"] == true })
	if m["success"] != false || !strings.Contains(m["message"].(string), "預設的 Codex 帳戶不是未登入狀態") || len(e.called("app-server")) != before {
		t.Fatalf("%v", m)
	}
	// method 看不懂：整個指令忽略，不登入
	n := len(e.tv.msgs)
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": "local-codex", "method": "qr"})
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": "local-codex", "method": 3.0})
	e.h.mu.Lock()
	busy := e.h.account("local-codex").rt.loginBusy
	e.h.mu.Unlock()
	e.tv.mu.Lock()
	grew := len(e.tv.msgs) != n
	e.tv.mu.Unlock()
	if busy || grew {
		t.Fatal("看不懂的 method 要整個忽略")
	}
	// 不是 Codex 的帳戶
	if msg := deviceCodeRefusal(&Account{Provider: "Claude"}); !strings.Contains(msg, "只有 Codex") {
		t.Fatal(msg)
	}
}

// 網頁重新載入：進行中的裝置碼登入在 init 之後重送一則進度（彈出視窗不送）
func TestDeviceCodeResentAfterInit(t *testing.T) {
	e, id := newDeviceEnv(t, deviceSpec(false, "", goodStart()))
	e.tv.send(map[string]any{"cmd": "accountLogin", "accountId": id, "method": "deviceCode"})
	e.tv.wait("驗證碼", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["deviceCode"] != nil })
	var got []map[string]any
	tv2 := &testView{t: t, h: e.h}
	tv2.v = e.h.addView(func(b []byte) error {
		m := decodeMsg(b)
		tv2.mu.Lock()
		tv2.msgs = append(tv2.msgs, m)
		tv2.mu.Unlock()
		return nil
	})
	tv2.send(map[string]any{"cmd": "ready", "mode": "popout"})
	tv2.send(map[string]any{"cmd": "ready", "mode": "main"})
	tv2.wait("重送", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["deviceCode"] != nil })
	tv2.mu.Lock()
	for _, m := range tv2.msgs {
		if m["type"] == "accountLogin" {
			got = append(got, m)
		}
	}
	tv2.mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("只有 main 視窗重送一次：%d", len(got))
	}
	e.tv.send(map[string]any{"cmd": "accountLoginCancel", "accountId": id})
	e.tv.wait("結束", func(m map[string]any) bool { return m["type"] == "accountLogin" && m["done"] == true })
}

func decodeMsg(b []byte) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	return m
}
