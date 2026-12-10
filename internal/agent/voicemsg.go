package agent

import (
	"context"
	"errors"
	"log"
	"path/filepath"
	"sync"
	"time"
)

// 輸入區的語音訊息（web-protocol 的 voiceMessage；C# 的 Hub/AgentHub.Voice.cs）：網頁錄下使用者的聲音（不呼叫系統的語音輸入），
// 這台把錄音存進對話的附件資料夾、以本機的 faster-whisper 轉成逐字稿（voicetranscriber，voicewhisper.go），
// 再當成一則訊息送進代理——代理收到逐字稿、錄音檔的路徑與「先用文字複誦使用者說了什麼再照做」的說明（voiceAgentText），
// 畫面上使用者那則是「語音訊息（0:12）」＋錄音附件。辨識期間輸入區顯示「正在辨識語音…」。
// 錄音以一般附件匯入（attImportBytes），辨識失敗時放進輸入區的附件（可以直接送出讓代理自己處理，或移除後再錄一次）；
// 辨識成功時連同輸入區原本的附件一起送出（送出被拒、輸入區顯示「正在辨識語音…」：辨識中不能送出）；沒聽到說話的內容：刪掉錄音、提示再錄一次。
//
// 〔遠端〕的 voiceMessage {uploads}（瀏覽器版）由同步的遠端執行者處理（sync_uploads.go：照 addUploaded 下載錄音，再走這裡的辨識與送出）；
// 本機網頁帶 uploads 的（其他電腦的桌面替另一台錄音）還沒做。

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
	dir, modelDir := h.attachmentDir(c.Meta.ID), h.modelImageDir(c.Meta.ID)
	name := voiceRecordingName(time.Now(), ext)
	voiceBusy[c]++
	h.postVoiceComposer(c)
	go h.voiceTranscribeAndSend(v, c, transcriber, dir, modelDir, name, data, voiceNormalizeWave(wave))
}

// voiceTranscribeAndSend（背景）：存檔、辨識，再回到鎖裡收尾
func (h *Hub) voiceTranscribeAndSend(v *View, c *Conv, transcriber voiceTranscriber, dir, modelDir, name string, data []byte, wave string) {
	att, tr, failure := func() (*attachment, voiceTranscript, string) {
		a, err := attImportBytes(data, name, dir, modelDir, false)
		if err != nil {
			log.Printf("對話 %s 的語音訊息存檔失敗：%v", c.Meta.ID, err)
			return nil, voiceTranscript{}, "錄音存檔失敗：" + err.Error()
		}
		a.Waveform = wave // 錄音時記下的波形：使用者訊息的泡泡裡畫成波形條
		t, err := transcriber.Transcribe(context.Background(), a.StoredPath)
		if err != nil {
			log.Printf("語音辨識失敗：%v", err)
			var ve *voiceTranscribeError
			if errors.As(err, &ve) {
				return a, voiceTranscript{}, ve.msg
			}
			return a, voiceTranscript{}, "語音辨識出錯：" + err.Error()
		}
		return a, t, ""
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
		attRemoveFiles(att)
		return
	}
	if att == nil { // 存檔失敗
		h.toastLevel(v, failure, "error")
		return
	}
	if failure != "" {
		// 錄音放進輸入區的附件：可以直接送出讓代理自己處理，或移除後再錄一次
		st := c.attState()
		st.pending = append(st.pending, att)
		if v != nil && v.mode == "remote" {
			st.uploadAttachments["voice:"+att.ID] = att.ID
		}
		c.dirtyComp = true
		h.postVoiceComposer(c)
		h.toastLevel(v, failure+"。錄音已放進輸入區的附件：可以直接送出讓代理自己處理，或移除後再錄一次", "error")
		return
	}
	text := voiceCleanTranscript(tr.Text)
	if text == "" {
		attRemoveFiles(att)
		h.toastLevel(v, "沒有聽到說話的內容，請再錄一次", "error")
		return
	}
	att.DurationSeconds = tr.Seconds
	h.finishVoiceMessage(c, att, text, tr.Seconds, v != nil && v.mode == "remote")
}

// finishVoiceMessage：辨識有內容，當成一則訊息送出（同 send：草稿變正式對話、執行中排進佇列）：錄音加進輸入區的附件，
// 和原本輸入區的附件一起帶出去；畫面上是「語音訊息（0:12）」，給代理的是逐字稿與說明（錄音路徑由附件說明帶）。呼叫時持有 h.mu
func (h *Hub) finishVoiceMessage(c *Conv, att *attachment, text string, seconds float64, remote ...bool) {
	display := voiceDisplayText(seconds)
	agentText := voiceAgentText(text, seconds)
	st := c.attState()
	st.pending = append(st.pending, att)
	if c.Meta.IsDraft {
		c.Meta.IsDraft = false
		c.Meta.Title = titleFrom(text) // 新對話的第一則是語音：標題用逐字稿（不是「語音訊息（0:12）」）
		c.Meta.CreatedAt = nowMs()
		h.settings.LastAccount = c.Meta.AccountID
		h.saveSettings()
	}
	var view *View
	if len(remote) > 0 && remote[0] {
		st.uploadAttachments["voice:"+att.ID] = att.ID
		view = remoteDiscardView()
	}
	atts := c.takeAttachmentsFor(view)
	if c.running {
		// 執行中：排進佇列（佇列顯示「語音訊息（0:12）（附 N 個檔案）」，錄音附件跟著這則走）
		c.queue = append(c.queue, QueuedMessage{ID: newID("q"), Text: agentText, atts: atts, display: display})
		c.dirtyComp = true
		return
	}
	h.startTurnShown(c, agentText, display, atts)
}
