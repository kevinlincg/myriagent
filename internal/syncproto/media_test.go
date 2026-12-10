package syncproto

import (
	"strings"
	"testing"
)

func TestParseRange(t *testing.T) {
	cases := []struct {
		h          string
		length     int64
		kind       RangeKind
		start, end int64
	}{
		{"", 100, RangeFull, 0, 0},
		{"bytes=0-9", 100, RangeSatisfiable, 0, 9},
		{"BYTES= 10 - ", 100, RangeSatisfiable, 10, 99},
		{"bytes=90-200", 100, RangeSatisfiable, 90, 99}, // 結尾超過總長縮到最後一個位元組
		{"bytes=100-", 100, RangeUnsatisfiable, 0, 0},
		{"bytes=-10", 100, RangeSuffix, 90, 99},
		{"bytes=-500", 100, RangeSuffix, 0, 99},
		{"bytes=-0", 100, RangeFull, 0, 0},
		{"bytes=0-1,5-6", 100, RangeFull, 0, 0},
		{"items=0-1", 100, RangeFull, 0, 0},
		{"bytes=5-1", 100, RangeFull, 0, 0},
		{"bytes=+1-2", 100, RangeFull, 0, 0},
		{"bytes=0-1", 0, RangeFull, 0, 0},
		{"bytes=10-", -1, RangeSatisfiable, 10, OpenEnd},
		{"bytes=-10", -1, RangeSuffix, OpenEnd, OpenEnd},
	}
	for _, c := range cases {
		k, s, e, _ := ParseRange(c.h, c.length)
		if k != c.kind || k != RangeFull && k != RangeUnsatisfiable && (s != c.start || e != c.end) {
			t.Errorf("ParseRange(%q, %d) = %v %d-%d，要 %v %d-%d", c.h, c.length, k, s, e, c.kind, c.start, c.end)
		}
	}
	if s, e, n, ok := ParseContentRange("bytes 0-9/100"); !ok || s != 0 || e != 9 || n != 100 {
		t.Fatal("Content-Range 解析")
	}
	for _, bad := range []string{"bytes 9-0/100", "bytes 0-100/100", "bytes 0-9/*", "items 0-9/100", "bytes -9/100"} {
		if _, _, _, ok := ParseContentRange(bad); ok {
			t.Errorf("%q 要不合格", bad)
		}
	}
	if s, e := ClampSegment(0, OpenEnd); s != 0 || e != MaxSegmentBytes-1 {
		t.Fatal("開放式要縮成 8 MB")
	}
	if s, e := ClampSegment(5, 10); s != 5 || e != 10 {
		t.Fatal("小於 8 MB 的照轉")
	}
	if _, e := ClampSegment(5, 100<<20); e != 5+MaxSegmentBytes-1 {
		t.Fatal("超過 8 MB 的縮成 8 MB")
	}
}

func TestFileNameEncoding(t *testing.T) {
	name := "報告 (v2)\"final\".pdf"
	enc := EncodeFileName(name)
	for i := 0; i < len(enc); i++ {
		if enc[i] >= 0x7f || enc[i] < 0x21 {
			t.Fatalf("X-File-Name 只能有 ASCII：%q", enc)
		}
	}
	if got := DecodeFileName(enc); got != "報告 (v2)_final_.pdf" {
		t.Fatalf("解碼後要清理：%q", got)
	}
	if DecodeFileName("UTF-8''%E5%A0") != "" || DecodeFileName("latin1''abc") != "" || DecodeFileName("UTF-8''%4") != "" {
		t.Fatal("壞掉的編碼要回空字串")
	}
	if got := CleanFileName(`..\..\evil\a‮gpj.exe`); got != "agpj.exe" {
		t.Fatalf("只留最後一段、去掉格式字元：%q", got)
	}
	long := strings.Repeat("字", 300) + ".txt"
	if c := CleanFileName(long); utf16Len(c) > 255 || !strings.HasSuffix(c, ".txt") {
		t.Fatalf("太長要截短並保留副檔名：%d", utf16Len(c))
	}
	cd := ContentDisposition("報告.pdf", true)
	if !strings.HasPrefix(cd, `attachment; filename="file.pdf"; filename*=UTF-8''%E5%A0%B1`) {
		t.Fatalf("Content-Disposition：%s", cd)
	}
	if SafeMediaContentType("IMAGE/PNG; charset=x") != "image/png" || SafeMediaContentType("image/svg+xml") != "" || SafeMediaContentType("text/html") != "" {
		t.Fatal("內容型別白名單")
	}
}

func TestUploadClaimsAndKeys(t *testing.T) {
	sha := strings.Repeat("a", 64)
	ok := []any{map[string]any{"uploadId": "u-1_A", "name": "a.txt", "size": float64(3), "sha256": sha}}
	if c, err := ParseUploadClaims(ok); err != nil || len(c) != 1 || c[0].Size != 3 {
		t.Fatalf("合格的 uploads：%v %v", c, err)
	}
	bad := [][]any{
		{},
		{map[string]any{"uploadId": "u.1", "name": "a", "size": float64(1), "sha256": sha}},
		{map[string]any{"uploadId": "u", "name": "a", "size": 1.5, "sha256": sha}},
		{map[string]any{"uploadId": "u", "name": "a", "size": float64(1), "sha256": strings.ToUpper(sha)}},
		{map[string]any{"uploadId": "u", "name": "a", "size": float64(1), "sha256": sha, "x": 1}},
		{map[string]any{"uploadId": "u", "name": "a", "size": float64(MaxAttachmentBytes + 1), "sha256": sha}},
		{ok[0], ok[0]},
	}
	for i, b := range bad {
		if _, err := ParseUploadClaims(b); err == nil {
			t.Errorf("第 %d 個不合格的 uploads 沒有被拒絕", i)
		}
	}
	dev, ref := NewDeviceID(), NewMediaRef()
	if !IsMediaRef(ref) {
		t.Fatal("參照形狀")
	}
	if d, r, ok := ParseMediaKey(MediaKey(dev, ref)); !ok || d != dev || r != ref {
		t.Fatal("媒體鍵")
	}
	for _, k := range []string{dev + ref, dev + "-" + strings.ToLower(ref), dev + "-" + ref + "x", "x-" + ref} {
		if _, _, ok := ParseMediaKey(k); ok {
			t.Errorf("%q 要不合格", k)
		}
	}
	if !IsAccessTokenWellFormed(AccessTokenPrefix+strings.Repeat("A", 43)) || IsAccessTokenWellFormed("chd_"+strings.Repeat("A", 43)) ||
		IsAccessTokenWellFormed(AccessTokenPrefix+strings.Repeat("A", 42)+"!") {
		t.Fatal("存取權杖的形狀")
	}
	// 型錄：addUploaded 是 1 級，voiceMessage 照代理輸入
	if EvaluateTier(map[string]any{"cmd": "addUploaded"}, TierFacts{}, false).Level != 1 {
		t.Fatal("addUploaded 是 1 級")
	}
	full := "FullAccess"
	if tr := EvaluateTier(map[string]any{"cmd": "voiceMessage"}, TierFacts{Mode: &full}, false); !tr.FullAccess {
		t.Fatal("完全自動的對話的語音訊息要 FullAccess")
	}
}
