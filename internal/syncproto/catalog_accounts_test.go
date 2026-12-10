package syncproto

import "testing"

func TestCatalogIdentityAndClaims(t *testing.T) {
	cases := []struct{ email, org, published, catalog, hint, want string }{
		{"ME@EXAMPLE.COM", "org", "", "", "", "claude:org:me@example.com"},
		{"me@example.com", "", "", "", "", ""},
		{"ME@example.com", "", "", "claude:org:me@example.com", "", ""},
		{"other@example.com", "", "", "claude:org:me@example.com", "", "claude:other@example.com"},
		{"me@example.com", "", "claude:org:me@example.com", "", "", "claude:org:me@example.com"},
		{"me@example.com", "", "", "claude:org:me@example.com", "other", "claude:me@example.com"},
	}
	for _, c := range cases {
		if got := ClaudeIdentityKey(c.email, c.org, c.published, c.catalog, c.hint); got != c.want {
			t.Errorf("%+v：%q", c, got)
		}
	}
	id := NewLogicalAccountID()
	claims := map[string]bool{}
	if got := ResolveLinkLogical("", id, map[string]bool{id: true}, nil, claims); got != id {
		t.Fatal(got)
	}
	if got := ResolveLinkLogical("", id, map[string]bool{id: true}, nil, claims); got != "" {
		t.Fatal("重複宣告被接受")
	}
	if got := ResolveLinkLogical(id, "", nil, nil, nil); got != id {
		t.Fatal("目錄對應沒有優先")
	}
}

func TestCatalogUsageWireValidation(t *testing.T) {
	id := NewLogicalAccountID()
	term := int64(1)
	p := UsagePublish{LogicalAccountID: id, Term: &term, Usage: SharedUsage{FetchedAt: 1, Source: UsageSourceAPI, Windows: []SharedUsageWindow{{Key: "five_hour", Label: "五小時", Percent: 20}}}}
	if why := ValidateUsagePublish(&p); why != "" {
		t.Fatal(why)
	}
	p.Usage.Source = UsageSourceSession
	if ValidateUsagePublish(&p) == "" {
		t.Fatal("帶 term 的 session 被接受")
	}
	p.Term = nil
	if why := ValidateUsagePublish(&p); why != "" {
		t.Fatal(why)
	}
	for _, k := range []string{"five_hour", "model:opus.5", "a b"} {
		encoded := UsageKeyEncode(k)
		if encoded == "" || UsageKeyDecode(encoded) != k {
			t.Fatal(k, encoded)
		}
	}
}
