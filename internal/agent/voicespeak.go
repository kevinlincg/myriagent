package agent

import (
	"os/exec"
	"runtime"
	"strings"
)

// 朗讀一則回覆（web-protocol 的 speakItem／speakStop；C# 的 Hub/AgentHub.QuickChat.cs 的 SpeakItem、QuickChatRules.SpeechText）：
// 臨時對話回覆下方的「朗讀」鈕，與面板「自動朗讀回覆」開著時一輪結束後的自動朗讀。宿主以語音通知同一個聲音引擎（speech.go：
// macOS 的 say、Linux 的 spd-say）念這則回覆的純文字，先停下正在念的。不看 voiceNotifications 開關。
// 瀏覽器版不送這兩個指令（網頁自己以瀏覽器的語音合成念）。
// 臨時對話本身（quickChat／quickChatEnd）還沒移植，這裡不要求對話是臨時的：網頁只在臨時對話送 speakItem。

const (
	speechMaxChars     = 20000           // 朗讀一則回覆最多念幾個字（超過截斷；QuickChatRules.MaxSpeechChars）
	speechCodeBlockSay = "（這裡有一段程式碼，略過）" // 程式碼區塊不念，換成這句
)

// speechToolCheck：這台有沒有聲音引擎可用（空字串＝有；否則是給人看的說明）。預設看系統的語音工具，測試換掉
var speechToolCheck = defaultSpeechToolCheck

func defaultSpeechToolCheck() string {
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("/usr/bin/say"); err != nil {
			return "這台沒有系統的語音工具（/usr/bin/say），沒辦法朗讀"
		}
		return ""
	}
	if _, err := exec.LookPath("spd-say"); err != nil {
		return "這台沒有 spd-say（speech-dispatcher），沒辦法朗讀；安裝之後再試（例如 sudo apt install speech-dispatcher）"
	}
	return ""
}

// speakableText：朗讀的文字：程式碼區塊換成一句說明、拿掉 Markdown 符號與網址（voiceClean）；沒有內容回空字串
func speakableText(markdown string) string {
	if strings.TrimSpace(markdown) == "" {
		return ""
	}
	return voiceClean(replaceFencedCode(strings.ReplaceAll(markdown, "\r\n", "\n")), speechMaxChars)
}

// replaceFencedCode：圍欄式程式碼區塊（``` 或 ~~~，前面可有空白）換成 speechCodeBlockSay。
// 照 C# 的規則式（RE2 沒有反向參照，改逐行掃）：開頭那行後面要有換行；結尾是同樣圍欄開頭的行，而且至少隔一行
// （緊接著開頭的下一行不算結尾，空的區塊會一路吞到文字結束）；沒有結尾就吞到文字結束
func replaceFencedCode(text string) string {
	lines := strings.Split(text, "\n")
	fenceOf := func(line string) string {
		t := strings.TrimLeft(line, " \t")
		if strings.HasPrefix(t, "```") {
			return "```"
		}
		if strings.HasPrefix(t, "~~~") {
			return "~~~"
		}
		return ""
	}
	var out []string
	for i := 0; i < len(lines); i++ {
		fence := fenceOf(lines[i])
		if fence == "" || i == len(lines)-1 { // 開頭那行後面要有換行
			out = append(out, lines[i])
			continue
		}
		end := len(lines) // 沒有結尾就吞到最後
		for j := i + 2; j < len(lines); j++ {
			if fenceOf(lines[j]) == fence {
				end = j + 1
				break
			}
		}
		out = append(out, speechCodeBlockSay)
		i = end - 1
	}
	return strings.Join(out, "\n")
}

func init() {
	registerCommand("speakItem", func(h *Hub, v *View, c *Conv, msg map[string]any) { h.speakItem(v, c, str(msg, "itemId")) })
	registerCommand("speakStop", func(h *Hub, v *View, c *Conv, msg map[string]any) { h.voice().stop() })
}

// speakItem：念出這則回覆的純文字；沒有文字就提示，這台沒有聲音引擎就說明。呼叫時持有 h.mu
func (h *Hub) speakItem(v *View, c *Conv, itemID string) {
	if c == nil || itemID == "" {
		return
	}
	it := c.item(itemID)
	text := ""
	if it != nil {
		text = speakableText(it.Text)
	}
	if text == "" {
		h.toastLevel(v, "這則沒有可以朗讀的文字", "info")
		return
	}
	if msg := speechToolCheck(); msg != "" {
		h.toastLevel(v, msg, "error")
		return
	}
	a := h.voice()
	a.stop()
	a.speak(text, h.voiceTuningSetting(), nil)
}
