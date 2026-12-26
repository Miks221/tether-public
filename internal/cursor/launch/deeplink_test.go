package launch

import (
	"net/url"
	"strings"
	"testing"
)

func TestPromptDeeplink(t *testing.T) {
	u, err := PromptDeeplink("修复 a&b=c + 测试 100%", "proj-a")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(u, "cursor://anysphere.cursor-deeplink/prompt?text=") || strings.Contains(u, " ") {
		t.Fatalf("url %s", u)
	}
	parsed, err := url.Parse(u)
	if err != nil {
		t.Fatal(err)
	}
	q := parsed.Query()
	if q.Get("text") != "修复 a&b=c + 测试 100%" || q.Get("workspace") != "proj-a" {
		t.Fatalf("round trip: %q %q", q.Get("text"), q.Get("workspace"))
	}
	if err := CheckDeeplink(u); err != nil {
		t.Fatalf("own deeplink fails the dispatcher check: %v", err)
	}
	if u2, _ := PromptDeeplink("x", ""); strings.Contains(u2, "workspace=") {
		t.Fatalf("empty workspace must be omitted: %s", u2)
	}
}

func TestPromptDeeplinkLimits(t *testing.T) {
	// 10,000 characters is the documented maximum of a deeplink URL
	ok := strings.Repeat("a", MaxDeeplink-len(promptBase)-len("?text="))
	if _, err := PromptDeeplink(ok, ""); err != nil {
		t.Fatalf("at the limit: %v", err)
	}
	if _, err := PromptDeeplink(ok+"a", ""); err == nil {
		t.Fatal("over the limit accepted")
	}
	if _, err := PromptDeeplink(strings.Repeat("长", 1200), ""); err == nil {
		t.Fatal("CJK text counts its percent-encoded length")
	}
	if _, err := PromptDeeplink("   ", ""); err == nil {
		t.Fatal("blank prompt accepted")
	}
}

func TestEncodeURIComponent(t *testing.T) {
	for in, want := range map[string]string{
		"a b":          "a%20b",
		"A-z_0.!~*'()": "A-z_0.!~*'()",
		"&=?#/+":       "%26%3D%3F%23%2F%2B",
		"é":            "%C3%A9",
	} {
		if got := encodeURIComponent(in); got != want {
			t.Fatalf("%q: %q want %q", in, got, want)
		}
	}
}
