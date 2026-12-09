package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// hotEnv：CLI 是一支 shell 腳本：--version 讀版本檔（測試中改檔案＝換版），其他參數轉給假 claude（本測試執行檔），
// 並把每次啟動時的版本記在 spawns 檔
type hotEnv struct {
	h      *Hub
	tv     *testView
	vf     string
	spawns string
}

func newHotEnv(t *testing.T) *hotEnv {
	h, tv := newTestHub(t)
	dir := t.TempDir()
	e := &hotEnv{h: h, tv: tv, vf: filepath.Join(dir, "version"), spawns: filepath.Join(dir, "spawns")}
	_ = os.WriteFile(e.vf, []byte("1.0.0"), 0o600)
	script := filepath.Join(dir, "claude")
	body := fmt.Sprintf("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then cat %q; exit 0; fi\ncat %q >> %q; echo >> %q\nexec %q \"$@\"\n", e.vf, e.vf, e.spawns, e.spawns, os.Args[0])
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	h.ar().cliPaths = map[string]string{"Claude": script}
	h.clis["Claude"] = &cliInfo{path: script, version: "1.0.0"}
	h.mu.Unlock()
	return e
}

// waitSpawns：等腳本記到 n 次啟動
func (e *hotEnv) waitSpawns(n int) {
	waitFor(e.tv.t, "腳本記下啟動版本", func() bool { return len(e.spawnedVersions()) >= n })
}

func (e *hotEnv) spawnedVersions() []string {
	b, _ := os.ReadFile(e.spawns)
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// bump：CLI 換成新版並讓中樞重新偵測（先等腳本記下上一次啟動的版本，免得和換檔搶）
func (e *hotEnv) bump(to string) {
	waitFor(e.tv.t, "腳本記下啟動版本", func() bool { return len(e.spawnedVersions()) > 0 })
	_ = os.WriteFile(e.vf, []byte(to), 0o600)
	e.h.redetectCLI("Claude", "app")
}

func (e *hotEnv) send(id, text string) {
	e.tv.send(map[string]any{"cmd": "send", "conversationId": id, "text": text})
}

func (e *hotEnv) state(id string) (running, alive bool, restart map[string]any) {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	c := e.h.convs[id]
	hd := e.h.header(c)
	r, _ := jsonRoundTrip(hd.Restart).(map[string]any)
	return c.running, e.h.alive(c), r
}

func (e *hotEnv) waitState(what string, id string, ok func(running, alive bool, r map[string]any) bool) {
	e.tv.t.Helper()
	waitFor(e.tv.t, what, func() bool {
		a, b, r := e.state(id)
		return ok(a, b, r)
	})
}

func jsonRoundTrip(v any) any {
	if v == nil {
		return nil
	}
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func (e *hotEnv) waitAssistant(sub string) {
	e.tv.t.Helper()
	e.tv.wait(sub, func(m map[string]any) bool {
		x := itemOf(m)
		return x != nil && x["kind"] == "Assistant" && strings.Contains(fmt.Sprint(x["html"]), sub)
	})
}

// 閒置的對話：換版時直接關掉程序，不出現 restart；下一則訊息用新版
func TestHotIdleClosedAndNextSendUsesNewVersion(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "第一則")
	e.waitAssistant("收到：第一則")
	e.waitState("閒置", id, func(r, a bool, _ map[string]any) bool { return !r && a })
	e.bump("2.0.0")
	_, alive, restart := e.state(id)
	if alive || restart != nil {
		t.Fatalf("閒置對話應直接關掉程序、沒有 restart：alive=%v %v", alive, restart)
	}
	e.send(id, "第二則")
	e.waitAssistant("收到：第二則")
	if v := e.spawnedVersions(); len(v) != 2 || v[0] != "1.0.0" || v[1] != "2.0.0" {
		t.Fatalf("啟動的版本 %v", v)
	}
}

// 執行中的對話：換版時不打斷，標頭有 restart；這一輪結束時才關掉程序，下一則訊息用新版
func TestHotRunningClosedAtTurnEnd(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "慢一點") // 不會自己結束
	e.waitState("執行中", id, func(r, a bool, _ map[string]any) bool { return r && a })
	e.bump("2.0.0")
	running, alive, restart := e.state(id)
	if !running || !alive {
		t.Fatalf("不該打斷：running=%v alive=%v", running, alive)
	}
	if restart == nil || restart["state"] != "waitingTurn" || restart["canApplyNow"] != true || restart["from"] != "1.0.0" || restart["to"] != "2.0.0" ||
		!strings.Contains(fmt.Sprint(restart["detail"]), "2.0.0") {
		t.Fatalf("restart %v", restart)
	}
	if v := e.cliViewHot(); v.RunningOnOldVersion != 1 || v.RestartPending != 1 {
		t.Fatalf("CLI 卡彙總 %+v", v)
	}
	e.tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	e.waitState("結束後關掉", id, func(r, a bool, rs map[string]any) bool { return !r && !a && rs == nil })
	e.send(id, "第二則")
	e.waitAssistant("收到：第二則")
	if v := e.spawnedVersions(); len(v) != 2 || v[1] != "2.0.0" {
		t.Fatalf("啟動的版本 %v", v)
	}
}

func (e *hotEnv) cliViewHot() CliView {
	e.h.mu.Lock()
	defer e.h.mu.Unlock()
	return e.h.cliViews()["Claude"]
}

// 等著使用者回應的卡片：換版時要等，不能關程序；回應、這一輪結束後才換
func TestHotWaitingCardMustWait(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "用工具")
	e.waitState("卡片等待中", id, func(r, a bool, _ map[string]any) bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.convs[id].waiting()
	})
	e.bump("2.0.0")
	time.Sleep(200 * time.Millisecond)
	running, alive, restart := e.state(id)
	if !running || !alive || restart == nil || restart["state"] != "waitingUser" || restart["canApplyNow"] != true {
		t.Fatalf("等卡片時要等：running=%v alive=%v %v", running, alive, restart)
	}
	// 回應卡片後這一輪結束 → 關掉
	e.h.mu.Lock()
	var itemID string
	for _, it := range e.h.convs[id].Items {
		if it.Status == "Waiting" {
			itemID = it.ID
		}
	}
	e.h.mu.Unlock()
	e.tv.send(map[string]any{"cmd": "approve", "conversationId": id, "itemId": itemID, "choice": "allow"})
	e.waitState("結束後關掉", id, func(r, a bool, rs map[string]any) bool { return !r && !a && rs == nil })
}

// 立即套用：停下、關掉、隱藏送出接續訊息（寫明版本、被打斷的工具與待回應的卡片），新版程序接手
func TestHotApplyNowInterruptsAndContinues(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "用工具")
	e.waitState("卡片等待中", id, func(r, a bool, _ map[string]any) bool {
		e.h.mu.Lock()
		defer e.h.mu.Unlock()
		return e.h.convs[id].waiting()
	})
	e.bump("2.0.0")
	e.tv.send(map[string]any{"cmd": "cliApplyNow", "conversationId": id})
	// 假 claude 會把收到的文字回出來：接續訊息的內容
	e.waitAssistant("Clode Myriagent 已把 Claude Code 由 1.0.0 更新為 2.0.0 並重新啟動")
	e.waitAssistant("使用者在重啟後尚未傳送新訊息")
	e.waitAssistant("執行指令：echo hello") // 待回應的卡片寫進接續訊息
	if v := e.spawnedVersions(); len(v) != 2 || v[1] != "2.0.0" {
		t.Fatalf("啟動的版本 %v", v)
	}
	e.h.mu.Lock()
	c := e.h.convs[id]
	hasNotice, hasHiddenUser := false, false
	for _, it := range c.Items {
		if it.Kind == "Notice" && it.NoticeKind == "cliUpdate" {
			hasNotice = true
		}
		if it.Kind == "User" && strings.Contains(it.Text, "系統通知") {
			hasHiddenUser = true
		}
	}
	e.h.mu.Unlock()
	if !hasNotice || hasHiddenUser {
		t.Fatalf("要有 cliUpdate 的 Notice、接續訊息不顯示成使用者訊息：%v %v", hasNotice, hasHiddenUser)
	}
	e.waitState("接續的一輪結束", id, func(r, a bool, rs map[string]any) bool { return !r && rs == nil })
}

// 沒有排定換版的對話：cliApplyNow 忽略
func TestHotApplyNowWithoutPendingIgnored(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "第一則")
	e.waitAssistant("收到：第一則")
	e.tv.send(map[string]any{"cmd": "cliApplyNow", "provider": "Claude"})
	e.tv.send(map[string]any{"cmd": "cliApplyNow", "provider": "Nope"})
	e.tv.send(map[string]any{"cmd": "cliApplyNow", "conversationId": id})
	time.Sleep(200 * time.Millisecond)
	if _, alive, _ := e.state(id); !alive {
		t.Fatal("沒有要換版的對話不該被關掉")
	}
}

// cliContinue：沒有自動接續（使用者剛按了停止）的對話，按「繼續」才隱藏送出接續訊息（寫明是使用者按的）
func TestHotContinueAfterNotContinued(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "慢一點")
	e.waitState("執行中", id, func(r, a bool, _ map[string]any) bool { return r && a })
	e.bump("2.0.0")
	e.h.mu.Lock()
	e.h.convs[id].stopping = true
	e.h.mu.Unlock()
	e.tv.send(map[string]any{"cmd": "cliApplyNow", "conversationId": id})
	_, _, restart := e.state(id)
	if restart == nil || restart["state"] != "notContinued" || restart["canContinue"] != true || restart["canApplyNow"] != false {
		t.Fatalf("restart %v", restart)
	}
	e.tv.send(map[string]any{"cmd": "cliContinue", "conversationId": id})
	// 接續訊息裡有「工具」兩個字，假 claude 會當成要跑工具而等核准：看得到新的一輪以新版程序在跑、restart 清掉
	e.waitState("接續的一輪", id, func(r, a bool, rs map[string]any) bool { return r && a && rs == nil })
	e.waitSpawns(2)
	if v := e.spawnedVersions(); len(v) != 2 || v[1] != "2.0.0" {
		t.Fatalf("啟動的版本 %v", v)
	}
	e.h.mu.Lock()
	hasNotice := false
	for _, it := range e.h.convs[id].Items {
		if it.Kind == "Notice" && it.NoticeKind == "cliUpdate" && strings.Contains(it.Text+it.HTML, "繼續") {
			hasNotice = true
		}
	}
	e.h.mu.Unlock()
	if !hasNotice {
		t.Fatal("按「繼續」要留一則 cliUpdate 的 Notice")
	}
	e.tv.send(map[string]any{"cmd": "stop", "conversationId": id})
	e.waitState("結束", id, func(r, a bool, rs map[string]any) bool { return !r && rs == nil })
	// 不在可繼續的狀態：忽略
	e.tv.send(map[string]any{"cmd": "cliContinue", "conversationId": id})
	e.tv.send(map[string]any{"cmd": "cliContinue"})
	time.Sleep(200 * time.Millisecond)
	if running, _, _ := e.state(id); running {
		t.Fatal("不該再開一輪")
	}
}

// cliCancelUpdate：Unix 上沒有排空階段，認得但什麼都不改
func TestHotCancelUpdateIgnored(t *testing.T) {
	e := newHotEnv(t)
	id := e.tv.newDraft()
	e.send(id, "慢一點")
	e.waitState("執行中", id, func(r, a bool, _ map[string]any) bool { return r && a })
	e.bump("2.0.0")
	e.tv.send(map[string]any{"cmd": "cliCancelUpdate", "provider": "Claude"})
	e.tv.send(map[string]any{"cmd": "cliCancelUpdate"})
	running, alive, restart := e.state(id)
	if !running || !alive || restart == nil || restart["state"] != "waitingTurn" {
		t.Fatalf("什麼都不該改：%v %v %v", running, alive, restart)
	}
}

// 更新不再因為有對話在執行而拒絕（Unix 上執行中的程序握著原本的檔案）
func TestHotUpdateNotBlockedByRunningConversation(t *testing.T) {
	e, _ := newCLIEnv(t, "1.1.0")
	e.h.mu.Lock()
	c := &Conv{Meta: ConvMeta{ID: "c1", AccountID: "local-claude", Provider: "Claude"}}
	c.init()
	c.running = true
	e.h.convs["c1"] = c
	e.h.clis["Claude"].cli.installKind = "npm"
	e.h.startCLIUpdate(e.tv.v, "Claude", false)
	busy := e.h.clis["Claude"].cli.busy
	errText := e.h.clis["Claude"].cli.actionError
	e.h.mu.Unlock()
	if busy || !strings.Contains(errText, "找不到 npm") {
		t.Fatalf("busy=%v err=%q", busy, errText)
	}
}

func TestHotTextRules(t *testing.T) {
	if formatElapsed(42000) != "42 秒" || formatElapsed(185000) != "3 分 5 秒" || formatElapsed(3720000) != "1 小時 2 分" || formatElapsed(120000) != "2 分" {
		t.Fatal("formatElapsed")
	}
	s := buildContinuation(contCtx{provider: "Codex", from: "1.0", to: "1.0", tools: []interruptedTool{{name: "Bash", title: "npm test", elapsedMs: 42000}}})
	if !strings.Contains(s, "為了更新 Codex 而重新啟動了它") || !strings.Contains(s, "〈Bash：npm test〉，已執行 42 秒") {
		t.Fatal(s)
	}
}
