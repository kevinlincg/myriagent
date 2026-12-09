package agent

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

func TestVoiceExtensionAndNames(t *testing.T) {
	for mime, want := range map[string]string{
		"audio/webm;codecs=opus": ".weba", "video/webm": ".weba", "audio/mp4": ".m4a", "audio/x-m4a": ".m4a",
		"audio/ogg": ".ogg", "AUDIO/WAV": ".wav", "text/plain": "", "": "",
	} {
		if got := voiceExtensionFor(mime); got != want {
			t.Errorf("%q → %q，應為 %q", mime, got, want)
		}
	}
	now := time.Date(2026, 10, 23, 8, 5, 9, 0, time.Local)
	if got := voiceRecordingName(now, ".weba"); got != "語音訊息_20261023_080509.weba" {
		t.Fatalf("檔名：%q", got)
	}
	for name, want := range map[string]bool{
		"語音訊息_20261023_080509.weba": true, "語音訊息_x (2).M4A": true, "語音訊息_x.mp3": false, "錄音.weba": false, "": false,
	} {
		if voiceIsRecordingName(name) != want {
			t.Errorf("voiceIsRecordingName(%q) 應為 %v", name, want)
		}
	}
}

func TestVoiceParseDataURL(t *testing.T) {
	enc := base64.StdEncoding.EncodeToString([]byte("abc"))
	if b, ext, ok := voiceParseDataURL("data:audio/webm;codecs=opus;base64," + enc); !ok || string(b) != "abc" || ext != ".weba" {
		t.Fatalf("合格的：%q %q %v", b, ext, ok)
	}
	if _, ext, ok := voiceParseDataURL("DATA:audio/mp4;BASE64," + enc); !ok || ext != ".m4a" {
		t.Fatal("大小寫不分")
	}
	bad := []string{
		"", "audio/webm;base64," + enc, "data:audio/webm," + enc, "data:image/png;base64," + enc,
		"data:audio/webm;base64,@@@", "data:audio/webm;base64,", "data:audio/webm;base64",
	}
	for _, s := range bad {
		if _, _, ok := voiceParseDataURL(s); ok {
			t.Errorf("不該收：%q", s)
		}
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, voiceMsgMaxBytes+1))
	if _, _, ok := voiceParseDataURL("data:audio/webm;base64," + big); ok {
		t.Fatal("超過上限不收")
	}
	exact := base64.StdEncoding.EncodeToString(make([]byte, voiceMsgMaxBytes))
	if b, _, ok := voiceParseDataURL("data:audio/webm;base64," + exact); !ok || len(b) != voiceMsgMaxBytes {
		t.Fatal("剛好上限要收")
	}
}

func TestVoiceTextRules(t *testing.T) {
	if got := voiceCleanTranscript("  你好 \n\n 世界\t！ "); got != "你好 世界 ！" {
		t.Fatalf("整理：%q", got)
	}
	if got := voiceCleanTranscript(strings.Repeat("字", voiceMsgMaxTranscript+50)); len([]rune(got)) != voiceMsgMaxTranscript {
		t.Fatalf("截斷：%d", len([]rune(got)))
	}
	for sec, want := range map[float64]string{0: "0:00", 12.9: "0:12", 75: "1:15", 3723: "1:02:03", -4: "0:00"} {
		if got := voiceFormatSeconds(sec); got != want {
			t.Errorf("%v 秒 → %q，應為 %q", sec, got, want)
		}
	}
	if voiceDisplayText(12) != "語音訊息（0:12）" || voiceDisplayText(0) != "語音訊息" {
		t.Fatal("畫面文字")
	}
	for s, want := range map[string]bool{"語音訊息": true, "語音訊息（0:12）": true, "語音訊息（1:02:03）": true, "語音訊息（12）": false, "你好": false} {
		if voiceIsDisplayText(s) != want {
			t.Errorf("voiceIsDisplayText(%q) 應為 %v", s, want)
		}
	}
	got := voiceAgentText(" 幫我 看一下 ", 12)
	for _, must := range []string{"，長 0:12。", "逐字稿：「幫我 看一下」", "先用一段文字複誦使用者說了什麼"} {
		if !strings.Contains(got, must) {
			t.Errorf("給代理的文字缺「%s」：%s", must, got)
		}
	}
	if strings.Contains(voiceAgentText("好", 0), "，長 ") {
		t.Fatal("長度不明不寫長度")
	}
	for in, want := range map[string]string{"0136985310": "0136985310", "0000": "", "": "", "12a": "", strings.Repeat("1", 65): "", strings.Repeat("1", 64): strings.Repeat("1", 64)} {
		if voiceNormalizeWave(in) != want {
			t.Errorf("波形 %q", in)
		}
	}
	for n, want := range map[int64]string{500: "500 B", 1536: "1.5 KB", 1048576: "1 MB", 1288490189: "1.2 GB"} {
		if got := voiceFormatSize(n); got != want {
			t.Errorf("大小 %d → %q，應為 %q", n, got, want)
		}
	}
}

func TestVoiceWorkerLine(t *testing.T) {
	l, ok := voiceParseWorkerLine(`{"event":"ready","device":"cpu","model":"small"}`)
	if !ok || l.Event != "ready" || l.Device != "cpu" || l.Model != "small" || l.HasID {
		t.Fatalf("ready：%+v", l)
	}
	l, ok = voiceParseWorkerLine(`{"id": 7, "ok": true, "text": "你好", "duration": 3.25}`)
	if !ok || !l.HasID || l.ID != 7 || !l.OK || l.Text != "你好" || !l.HasDur || l.Duration != 3.25 {
		t.Fatalf("結果：%+v", l)
	}
	for _, s := range []string{"", "  ", "Warning: x", "[1,2]", "{壞掉"} {
		if _, ok := voiceParseWorkerLine(s); ok {
			t.Errorf("不是 JSON 物件不該收：%q", s)
		}
	}
	if voiceRequestLine(3, `/a "b"/x.weba`) != `{"id":3,"path":"/a \"b\"/x.weba"}` {
		t.Fatalf("請求：%s", voiceRequestLine(3, `/a "b"/x.weba`))
	}
	if !strings.Contains(voiceStartFailure("", "ModuleNotFoundError: No module named 'faster_whisper'"), "pip3 install faster-whisper") {
		t.Fatal("缺 faster-whisper 要說怎麼裝")
	}
	if !strings.Contains(voiceStartFailure("faster-whisper 沒有安裝：x", ""), "faster-whisper") {
		t.Fatal("fatal 的說明")
	}
	if !strings.Contains(voiceStartFailure("No module named 'numpy'", ""), "numpy") {
		t.Fatal("缺 numpy")
	}
	if voiceStartFailure("", "  ") != "語音辨識程序沒有啟動" {
		t.Fatal("沒有說明")
	}
	long := voiceStartFailure("", strings.Repeat("x", 500))
	if !strings.HasPrefix(long, "語音辨識程序沒有啟動：…") || len([]rune(long)) > 330 {
		t.Fatalf("要截短：%d", len([]rune(long)))
	}
}

func TestSpeakableText(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"   ", ""},
		{"**好的**，看 https://example.test/a 就知道", "好的，看 連結 就知道"},
		{"先這樣：\n```go\nfmt.Println(1)\n```\n再那樣", "先這樣： " + speechCodeBlockSay + " 再那樣"},
		{"前\n~~~\ncode\n~~~\n後", "前 " + speechCodeBlockSay + " 後"},
		{"```\n未結尾的程式碼\n還有一行", speechCodeBlockSay},                              // 沒有結尾：吞到最後
		{"說明\n  ```sh\nls\n  ```  \n完", "說明 " + speechCodeBlockSay + " 完"},      // 縮排的圍欄
		{"```\n```\n之後的字", speechCodeBlockSay},                                  // 緊接著的下一行不算結尾（照 C# 規則式）
		{"```\n\n```\n之後的字", speechCodeBlockSay + " 之後的字"},                      // 隔一行就算
		{"~~~\nx\n```\ny\n~~~\n完", speechCodeBlockSay + " 完"},                   // 結尾要同種圍欄
		{"第一段\r\n```\r\nx\r\n```\r\n第二段", "第一段 " + speechCodeBlockSay + " 第二段"}, // CRLF
		{"行內 ```not fence``` 不算", "行內 not fence 不算"},
		{"最後一行是圍欄```", "最後一行是圍欄"},
	}
	for i, c := range cases {
		if got := speakableText(c.in); got != c.want {
			t.Errorf("第 %d 個：得到 %q，應為 %q", i, got, c.want)
		}
	}
	if n := len([]rune(speakableText(strings.Repeat("字", speechMaxChars+10)))); n != speechMaxChars {
		t.Fatalf("截斷：%d", n)
	}
}
