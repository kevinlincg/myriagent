package syncproto

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNewFieldKinds(t *testing.T) {
	dev := NewDeviceID()
	good := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	cases := []struct {
		name string
		f    field
		v    any
		ok   bool
	}{
		{"bool 對", field{kind: fBool}, true, true},
		{"bool 錯", field{kind: fBool}, "true", false},
		{"deviceId 對", field{kind: fDeviceID}, dev, true},
		{"deviceId 錯", field{kind: fDeviceID}, "x", false},
		{"requestId 對", field{kind: fRequestID}, NewULID(time.Now()), true},
		{"requestId 錯", field{kind: fRequestID}, "abc", false},
		{"邏輯帳戶 對", field{kind: fLogicalAccount}, LogicalAccountID(dev, "a"), true},
		{"邏輯帳戶 錯", field{kind: fLogicalAccount}, dev, false},
		{"textN 對", textN(3, false), "三個字", true},
		{"textN 太長", textN(3, false), "四個字元", false},
		{"nullable 列舉 對", enumOpt(false, "a", "b"), "a", true},
		{"nullable 列舉 錯", enumOpt(false, "a", "b"), "c", false},
		{"uploads 對", field{kind: fUploads}, []any{map[string]any{"uploadId": "u1", "name": "a.txt", "size": 3.0, "sha256": good}}, true},
		{"uploads 缺欄位", field{kind: fUploads}, []any{map[string]any{"uploadId": "u1"}}, false},
		{"uploads 不是陣列", field{kind: fUploads}, "x", false},
		{"custom 通過", custom(false, func(any) error { return nil }), 1, true},
		{"custom 不過", custom(false, func(any) error { return errors.New("no") }), 1, false},
	}
	for _, c := range cases {
		if err := checkField("k", c.f, c.v); (err == nil) != c.ok {
			t.Errorf("%s：err=%v", c.name, err)
		}
	}
}

func TestNullableEnumAcceptsNullInCatalog(t *testing.T) {
	saved := catalog["w2null"]
	t.Cleanup(func() { delete(catalog, "w2null"); _ = saved })
	RegisterCommand("w2null", CommandSpec{Route: RouteDevice, fields: map[string]field{"cmd": reqField(fString), "mode": enumOpt(true, "a")}})
	if err := CheckShape(map[string]any{"cmd": "w2null", "mode": nil}); err != nil {
		t.Fatalf("null 要收：%v", err)
	}
	if err := CheckShape(map[string]any{"cmd": "w2null", "mode": "z"}); err == nil {
		t.Fatal("不在列舉要拒絕")
	}
}

func TestRegisterOutputsAndFeatures(t *testing.T) {
	if !OutputAllowed("send", "sendRejected") || OutputAllowed("send", "w2x") || !OutputAllowed("whatever", "toast") {
		t.Fatal("既有的白名單不能變")
	}
	RegisterOutputs("w2out", "foo", "bar")
	if !OutputAllowed("w2out", "foo") || !OutputAllowed("w2out", "bar") || OutputAllowed("w2out", "baz") {
		t.Fatal("登記的輸出沒生效")
	}
	RegisterFeature("w2feat")
	RegisterFeature("w2feat")
	n := 0
	for _, f := range Features() {
		if f == "w2feat" {
			n++
		}
	}
	if n != 1 || !strings.Contains(strings.Join(Features(), ","), FeatureConv+","+FeatureCmd) {
		t.Fatalf("功能旗標 %v", Features())
	}
}
