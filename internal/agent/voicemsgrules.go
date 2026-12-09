package agent

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
)

// 輸入區語音訊息的純規則（C# 的 Protocol/Agents/VoiceMessageRules.cs、Voice/VoiceToolRules.cs）：
// 網頁錄音、宿主存檔並以本機 faster-whisper 轉成逐字稿，連錄音檔交給代理；代理先用文字複誦使用者說的內容、再照做。

const (
	voiceMsgMaxBytes      = 20 * 1024 * 1024 // 錄音檔最大位元組（網頁以 32 kbps 錄 5 分鐘約 1.2 MB；手機的 AAC 可能大一些）
	voiceMsgMaxTranscript = 20000            // 逐字稿最多交給代理幾個字（超過截斷）
	voiceMsgFilePrefix    = "語音訊息_"          // 錄音檔名前綴（宿主以它認出是語音訊息的錄音）
	voiceMsgMaxWaveBars   = 64               // 錄音波形最多幾格

	voiceGPUModel = "large-v3" // 有可用的 GPU 時用的模型
	voiceCPUModel = "small"    // 沒有 GPU 時改用的模型（CPU 跑 large-v3 太慢）

	voiceIdleTimeout         = 10 * time.Minute // 辨識程序閒置多久就結束（釋放記憶體；下一則語音再啟動）
	voiceFirstRequestTimeout = 5 * time.Minute  // 第一則（含啟動程序、載入模型；模型還沒下載時要先下載）最多等多久
	voiceRequestTimeout      = 2 * time.Minute  // 之後每一則最多等多久
)

// voiceExtensionFor：錄音的 MIME → 副檔名。Chromium 的 MediaRecorder 是 WebM（Opus），存成 .weba（.webm 會被當成影片去擷取畫面）；
// Safari（iOS）是 MP4（AAC），存成 .m4a；Firefox 是 Ogg。不認得的回空字串（不收）
func voiceExtensionFor(mime string) string {
	t := strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	switch t {
	case "audio/webm", "video/webm":
		return ".weba"
	case "audio/mp4", "audio/x-m4a", "audio/aac", "video/mp4":
		return ".m4a"
	case "audio/ogg", "audio/opus":
		return ".ogg"
	case "audio/wav", "audio/x-wav", "audio/wave":
		return ".wav"
	}
	return ""
}

// voiceRecordingName：錄音檔名「語音訊息_yyyyMMdd_HHmmss.副檔名」（now 是本機時間）
func voiceRecordingName(now time.Time, ext string) string {
	return voiceMsgFilePrefix + now.Format("20060102_150405") + ext
}

// voiceIsRecordingName：是不是語音訊息的錄音檔名（前綴＋認得的副檔名）
func voiceIsRecordingName(name string) bool {
	if !strings.HasPrefix(name, voiceMsgFilePrefix) {
		return false
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".weba", ".m4a", ".ogg", ".wav":
		return true
	}
	return false
}

// voiceParseDataURL：網頁送來的 data:audio/…;base64,… → 位元組與副檔名；不是認得的音訊格式、不是 base64、空的或超過上限回 false
func voiceParseDataURL(dataURL string) ([]byte, string, bool) {
	if len(dataURL) < 5 || !strings.EqualFold(dataURL[:5], "data:") {
		return nil, "", false
	}
	comma := strings.IndexByte(dataURL, ',')
	if comma < 0 {
		return nil, "", false
	}
	header := dataURL[5:comma]
	const b64 = ";base64"
	if len(header) < len(b64) || !strings.EqualFold(header[len(header)-len(b64):], b64) {
		return nil, "", false
	}
	ext := voiceExtensionFor(header[:len(header)-len(b64)])
	if ext == "" {
		return nil, "", false
	}
	// base64 每 4 字是 3 位元組：先以長度擋掉太大的，不必先解碼
	if int64(len(dataURL)-comma-1)*3/4 > voiceMsgMaxBytes+3 {
		return nil, "", false
	}
	data, err := base64.StdEncoding.DecodeString(dataURL[comma+1:])
	if err != nil || len(data) == 0 || len(data) > voiceMsgMaxBytes {
		return nil, "", false
	}
	return data, ext, true
}

// voiceCleanTranscript：逐字稿整理：去掉頭尾空白、連續的空白與換行併成一個空格，超過上限截斷
func voiceCleanTranscript(s string) string {
	var out []rune
	space := false
	for _, r := range s {
		if unicode.IsSpace(r) {
			space = len(out) > 0
			continue
		}
		if space {
			out = append(out, ' ')
		}
		space = false
		out = append(out, r)
		if len(out) >= voiceMsgMaxTranscript {
			break
		}
	}
	return string(out)
}

// voiceFormatSeconds：0:12、1:02:03（一小時以上才有時）
func voiceFormatSeconds(sec float64) string {
	if sec < 0 {
		sec = 0
	}
	t := int64(sec) // 同 C# TimeSpan.ToString：截掉小數
	if t >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", t/3600, t%3600/60, t%60)
	}
	return fmt.Sprintf("%d:%02d", t/60, t%60)
}

// voiceAgentText：交給代理的文字：說明這是語音、逐字稿可能有辨識錯誤，要求先用文字複誦使用者說的內容。seconds<=0 表示長度不明
func voiceAgentText(transcript string, seconds float64) string {
	length := ""
	if seconds > 0 {
		length = "，長 " + voiceFormatSeconds(seconds)
	}
	return "（這則是使用者的語音訊息" + length + "。錄音檔在附件裡；下面是這台電腦以本機語音辨識〔faster-whisper〕轉出的逐字稿，" +
		"可能有同音錯字、漏字或標點錯誤。）\n\n" +
		"逐字稿：「" + voiceCleanTranscript(transcript) + "」\n\n" +
		"請先用一段文字複誦使用者說了什麼（照語意修正明顯的辨識錯誤，聽不清楚或不確定的地方標出來），再依這段內容回應或執行。"
}

// voiceDisplayText：畫面、紀錄與同步看的文字：「語音訊息（0:12）」；長度不明時只有「語音訊息」
func voiceDisplayText(seconds float64) string {
	if seconds > 0 {
		return "語音訊息（" + voiceFormatSeconds(seconds) + "）"
	}
	return "語音訊息"
}

var reVoiceDisplay = regexp.MustCompile(`^語音訊息(（\d+(:\d{2}){1,2}）)?$`)

// voiceIsDisplayText：是 voiceDisplayText 產生的文字
func voiceIsDisplayText(s string) bool { return reVoiceDisplay.MatchString(s) }

// voiceNormalizeWave：錄音的波形：只認 1～64 個 0～9 的數字，其他（空字串、全是 0）回空字串（不存）
func voiceNormalizeWave(wave string) string {
	if wave == "" || len(wave) > voiceMsgMaxWaveBars {
		return ""
	}
	nonZero := false
	for _, r := range wave {
		if r < '0' || r > '9' {
			return ""
		}
		if r != '0' {
			nonZero = true
		}
	}
	if !nonZero {
		return ""
	}
	return wave
}

// voiceFormatSize：附件大小的顯示（B、KB、MB、GB；同 AgentAttachmentRules.FormatSize）
func voiceFormatSize(n int64) string {
	trim := func(f float64, digits int) string {
		s := fmt.Sprintf("%.*f", digits, f)
		if strings.Contains(s, ".") {
			s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
		}
		return s
	}
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return trim(float64(n)/1024, 1) + " KB"
	case n < 1024*1024*1024:
		return trim(float64(n)/1024/1024, 1) + " MB"
	}
	return trim(float64(n)/1024/1024/1024, 2) + " GB"
}

// ---- 辨識程序的輸出與說明（VoiceToolRules）----

// voiceWorkerLine：辨識程序回的一行：事件（ready、fatal）或某一個請求的結果
type voiceWorkerLine struct {
	Event    string
	ID       int64
	HasID    bool
	OK       bool
	Text     string
	Duration float64
	HasDur   bool
	Error    string
	Device   string
	Model    string
}

// voiceParseWorkerLine：辨識程序的一行 JSON；不是 JSON 物件（Python 的警告印到 stdout 之類）回 false
func voiceParseWorkerLine(line string) (voiceWorkerLine, bool) {
	t := strings.TrimSpace(line)
	if t == "" || t[0] != '{' {
		return voiceWorkerLine{}, false
	}
	var o map[string]json.RawMessage
	if json.Unmarshal([]byte(t), &o) != nil {
		return voiceWorkerLine{}, false
	}
	var l voiceWorkerLine
	s := func(k string) string {
		var v string
		if raw, ok := o[k]; ok && json.Unmarshal(raw, &v) == nil {
			return v
		}
		return ""
	}
	l.Event, l.Text, l.Error, l.Device, l.Model = s("event"), s("text"), s("error"), s("device"), s("model")
	if raw, ok := o["id"]; ok {
		var f float64
		if json.Unmarshal(raw, &f) == nil && f == float64(int64(f)) {
			l.ID, l.HasID = int64(f), true
		}
	}
	if raw, ok := o["ok"]; ok {
		_ = json.Unmarshal(raw, &l.OK)
	}
	if raw, ok := o["duration"]; ok {
		var f float64
		if json.Unmarshal(raw, &f) == nil {
			l.Duration, l.HasDur = f, true
		}
	}
	return l, true
}

// voiceRequestLine：送給辨識程序的一行 {"id":n,"path":"…"}
func voiceRequestLine(id int64, audioPath string) string {
	b, _ := json.Marshal(map[string]any{"id": id, "path": audioPath})
	return string(b)
}

// voiceStartFailure：程序在 ready 之前就結束（或回 fatal）時給人看的說明：缺 faster-whisper、numpy 的提示怎麼裝，其他照原文（截短）
func voiceStartFailure(fatal, stderrTail string) string {
	detail := stderrTail
	if strings.TrimSpace(fatal) != "" {
		detail = fatal
	}
	switch {
	case strings.Contains(detail, "No module named 'faster_whisper'") || strings.Contains(detail, "faster-whisper 沒有安裝"):
		return "這台電腦的 Python 沒有安裝 faster-whisper（在終端機執行 pip3 install faster-whisper 後再試）"
	case strings.Contains(detail, "No module named 'numpy'"):
		return "這台電腦的 Python 沒有安裝 numpy（在終端機執行 pip3 install numpy 後再試）"
	}
	detail = strings.TrimSpace(detail)
	if r := []rune(detail); len(r) > 300 {
		detail = "…" + string(r[len(r)-300:])
	}
	if detail == "" {
		return "語音辨識程序沒有啟動"
	}
	return "語音辨識程序沒有啟動：" + detail
}
