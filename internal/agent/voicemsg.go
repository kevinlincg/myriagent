package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// 輸入區的語音訊息（web-protocol 的 voiceMessage；C# 的 Hub/AgentHub.Voice.cs）：網頁錄下使用者的聲音（不呼叫系統的語音輸入），
// 這台把錄音存進對話的附件資料夾、以本機的 faster-whisper 轉成逐字稿（voicetranscriber，voicewhisper.go），
// 再當成一則訊息送進代理——代理收到逐字稿、錄音檔的路徑與「先用文字複誦使用者說了什麼再照做」的說明（voiceAgentText），
// 畫面上使用者那則是「語音訊息（0:12）」＋錄音附件。辨識期間輸入區顯示「正在辨識語音…」。
// 辨識失敗：錄音留在對話的附件資料夾並提示原因與路徑；沒聽到說話的內容：刪掉錄音、提示再錄一次。
//
// 還沒做（相依其他部分）：
//   - 〔遠端〕的 voiceMessage {uploads}（瀏覽器版、其他電腦的桌面）要等 hub 同步的遠端指令與 addUploaded 的上傳下載（sync_remote.go）接上；
//   - 輸入區的待送附件（Go 版目前沒有）：失敗時錄音「放回輸入區的附件」、輸入區原本的附件一起送出、辨識中拒絕送出，等附件功能移植後再接；
//     現在失敗時只提示錄音存在哪裡，成功時路徑寫進給代理的文字（BuildAttachmentNote 的格式）。

// 各中樞的辨識器（第一次用到時建立；測試以 setVoiceTranscriber 換成假的）
var hubVoiceTranscribers sync.Map // *Hub → voiceTranscriber

func (h *Hub) voiceTranscriber() voiceTranscriber {
	if t, ok := hubVoiceTranscribers.Load(h); ok {
		return t.(voiceTranscriber)
	}
	t, _ := hubVoiceTranscribers.LoadOrStore(h, voiceTranscriber(newWhisperTranscriber(filepath.Join(h.root, "voice"))))
	return t.(voiceTranscriber)
}

// setVoiceTranscriber：接上辨識器（測試用）；傳 nil 表示這台沒有辨識器
func setVoiceTranscriber(h *Hub, t voiceTranscriber) {
	if t == nil {
		hubVoiceTranscribers.Store(h, voiceTranscriber(noVoiceTranscriber{}))
		return
	}
	hubVoiceTranscribers.Store(h, t)
}

// noVoiceTranscriber：明確沒有辨識器
type noVoiceTranscriber struct{}

func (noVoiceTranscriber) Transcribe(context.Context, string) (voiceTranscript, error) {
	return voiceTranscript{}, voiceFail("這台電腦沒有啟用語音訊息")
}

// 辨識中的對話（輸入區顯示「正在辨識語音…」）：受 h.mu 保護
var voiceBusy = map[*Conv]int{}

// postVoiceComposer：重送輸入區（辨識中帶忙碌文字）。呼叫時持有 h.mu
func (h *Hub) postVoiceComposer(c *Conv) {
	comp := c.composer()
	if voiceBusy[c] > 0 {
		comp.Busy = true
		text := "正在辨識語音…"
		comp.BusyText = &text
	}
	h.sendToOpen(c.Meta.ID, map[string]any{"type": "composer", "conversationId": c.Meta.ID, "composer": comp})
}

func init() {
	// 這台接上了辨識程序（輸入區顯示麥克風鈕）
	registerInitField("voiceInput", func(h *Hub, v *View) any { return true })
	registerCommand("voiceMessage", func(h *Hub, v *View, c *Conv, msg map[string]any) {
		h.voiceMessage(v, c, str(msg, "dataUrl"), str(msg, "wave"), msg["uploads"] != nil)
	})
}

// voiceMessage：本機的 voiceMessage：存錄音、辨識、送出。呼叫時持有 h.mu；辨識在背景做
func (h *Hub) voiceMessage(v *View, c *Conv, dataURL, wave string, hasUploads bool) {
	if c == nil {
		return
	}
	if hasUploads && dataURL == "" {
		h.toastLevel(v, "這一版還不能處理上傳的語音訊息（遠端語音要等同步的上傳功能）", "error")
		return
	}
	data, ext, ok := voiceParseDataURL(dataURL)
	if !ok {
		h.toastLevel(v, "錄音的格式讀不了，或超過 "+voiceFormatSize(voiceMsgMaxBytes), "error")
		return
	}
	transcriber := h.voiceTranscriber()
	dir := filepath.Join(h.convDir(c.Meta.ID), "attachments")
	name := voiceRecordingName(time.Now(), ext)
	voiceBusy[c]++
	h.postVoiceComposer(c)
	go h.voiceTranscribeAndSend(v, c, transcriber, dir, name, data, voiceNormalizeWave(wave))
}

// voiceStorePath：attachments 資料夾裡不重名的路徑（重名加「 (2)」）
func voiceStorePath(dir, name string) string {
	p := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	base := strings.TrimSuffix(name, ext)
	for i := 2; ; i++ {
		if _, err := os.Stat(p); err != nil {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("%s (%d)%s", base, i, ext))
	}
}

// voiceTranscribeAndSend（背景）：存檔、辨識，再回到鎖裡收尾
func (h *Hub) voiceTranscribeAndSend(v *View, c *Conv, transcriber voiceTranscriber, dir, name string, data []byte, wave string) {
	path, tr, failure := func() (string, voiceTranscript, string) {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("對話 %s 的語音訊息存檔失敗：%v", c.Meta.ID, err)
			return "", voiceTranscript{}, "錄音存檔失敗：" + err.Error()
		}
		p := voiceStorePath(dir, name)
		if err := os.WriteFile(p, data, 0o644); err != nil {
			log.Printf("對話 %s 的語音訊息存檔失敗：%v", c.Meta.ID, err)
			return "", voiceTranscript{}, "錄音存檔失敗：" + err.Error()
		}
		t, err := transcriber.Transcribe(context.Background(), p)
		if err != nil {
			log.Printf("語音辨識失敗：%v", err)
			var ve *voiceTranscribeError
			if errors.As(err, &ve) {
				return p, voiceTranscript{}, ve.msg
			}
			return p, voiceTranscript{}, "語音辨識出錯：" + err.Error()
		}
		return p, t, ""
	}()

	h.mu.Lock()
	defer h.mu.Unlock()
	defer h.kick()
	voiceBusy[c]--
	if voiceBusy[c] <= 0 {
		delete(voiceBusy, c)
	}
	h.postVoiceComposer(c)
	if h.convs[c.Meta.ID] != c { // 辨識期間對話被刪或草稿被丟棄：不留下孤兒檔案
		if path != "" {
			_ = os.Remove(path)
		}
		return
	}
	if path == "" { // 存檔失敗
		h.toastLevel(v, failure, "error")
		return
	}
	if failure != "" {
		h.toastLevel(v, failure+"。錄音存在 "+path+"，可以請代理直接處理，或再錄一次", "error")
		return
	}
	text := voiceCleanTranscript(tr.Text)
	if text == "" {
		_ = os.Remove(path)
		h.toastLevel(v, "沒有聽到說話的內容，請再錄一次", "error")
		return
	}
	h.finishVoiceMessage(c, path, name, text, tr.Seconds, wave)
}

// finishVoiceMessage：辨識有內容，當成一則訊息送出（同 send：草稿變正式對話、執行中排進佇列）。呼叫時持有 h.mu
func (h *Hub) finishVoiceMessage(c *Conv, path, name, text string, seconds float64, wave string) {
	display := voiceDisplayText(seconds)
	agentText := voiceAgentText(text, seconds) + "\n\n---\n使用者附加了以下檔案（已存在這台電腦，可用工具直接讀取）：\n1. 檔案「" + filepath.Base(path) + "」：" + path
	if c.Meta.IsDraft {
		c.Meta.IsDraft = false
		c.Meta.Title = titleFrom(text) // 新對話的第一則是語音：標題用逐字稿（不是「語音訊息（0:12）」）
		c.Meta.CreatedAt = nowMs()
		h.settings.LastAccount = c.Meta.AccountID
		h.saveSettings()
	}
	if c.running {
		// 佇列只有一個文字欄位：排的是給代理的文字（顯示文字與錄音附件等附件功能移植後再補）
		c.queue = append(c.queue, QueuedMessage{ID: newID("q"), Text: agentText})
		c.dirtyComp = true
		return
	}
	h.startTurn(c, agentText)
	for i := len(c.Items) - 1; i >= 0; i-- {
		if it := c.Items[i]; it.Kind == "User" {
			it.HTML = renderUserText(display)
			var size int64
			if fi, err := os.Stat(path); err == nil {
				size = fi.Size()
			}
			it.Attachments = []Attachment{{ID: newID("a"), Name: filepath.Base(path), Kind: "Document", Size: voiceFormatSize(size), Path: path, Wave: wave}}
			c.touch(it)
			break
		}
	}
}
