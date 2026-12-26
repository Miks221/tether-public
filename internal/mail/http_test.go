package mail

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func (er *entryRig) get(t *testing.T, path, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, er.srv.URL+path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestHealthzAndUnknownPaths(t *testing.T) {
	er := newEntryRig(t)
	if code, body := er.get(t, "/healthz", ""); code != 200 || strings.TrimSpace(body) != "ok" {
		t.Fatalf("healthz: %d %q", code, body)
	}
	for _, p := range []string{"/", "/relay/v1/pairable", "/mcp/x"} {
		if code, _ := er.get(t, p, ""); code != http.StatusNotFound {
			t.Fatalf("%s: %d", p, code)
		}
	}
	// under /mail/v1/ the watch token comes first: without it (or with a
	// participant key) any path is 401, with it an unknown path is 404
	for _, tok := range []string{"", er.keys["grok"]} {
		if code, _ := er.get(t, "/mail/v1/other", tok); code != http.StatusUnauthorized {
			t.Fatalf("/mail/v1/other without a watch token: %d", code)
		}
	}
	if code, _ := er.get(t, "/mail/v1/other", er.tok["mac"]); code != http.StatusNotFound {
		t.Fatalf("/mail/v1/other with a watch token: %d", code)
	}
}

func TestWatchLongPollSummary(t *testing.T) {
	er := newEntryRig(t)
	er.grant("grok", "kiro-mac")
	code, body := er.get(t, "/mail/v1/watch", er.tok["mac"])
	if code != 200 {
		t.Fatalf("watch: %d %s", code, body)
	}
	var v WatchView
	json.Unmarshal([]byte(body), &v)
	if v.Protocol != 1 || len(v.Seats) != 2 {
		t.Fatalf("view: %s", body)
	}
	got := make(chan string, 1)
	go func() {
		_, b := er.get(t, "/mail/v1/watch?cursor="+v.Cursor+"&wait=30", er.tok["mac"])
		got <- b
	}()
	time.Sleep(100 * time.Millisecond)
	er.send("grok", SendInput{To: "kiro-mac", Subject: "要摘要的主题", Body: "正文绝不出现"})
	select {
	case b := <-got:
		if !strings.Contains(b, "要摘要的主题") || strings.Contains(b, "正文绝不出现") || !strings.Contains(b, `"origin":"cloud"`) {
			t.Fatalf("long poll: %s", b)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the long poll did not return")
	}
	// a key is no watch token, and the other way round
	if code, _ := er.get(t, "/mail/v1/watch", er.keys["kiro-mac"]); code != http.StatusUnauthorized {
		t.Fatalf("a participant key on watch: %d", code)
	}
	if code, _ := er.get(t, "/mail/v1/watch?wait=99", er.tok["mac"]); code != http.StatusBadRequest {
		t.Fatalf("wait out of range: %d", code)
	}
}

func (er *entryRig) mark(t *testing.T, machine, body string) (int, map[string]string) {
	t.Helper()
	code, raw := postRawBody(t, er, "/mail/v1/mark", er.tok[machine], body, nil)
	var res struct {
		Results map[string]string `json:"results"`
	}
	json.Unmarshal([]byte(raw), &res)
	return code, res.Results
}

func TestMarkOverHTTP(t *testing.T) {
	er := newEntryRig(t)
	er.grant("grok", "kiro-mac")
	m := er.send("grok", SendInput{To: "kiro-mac"})
	code, res := er.mark(t, "omen", `{"action":"release","req":"omen.1","ids":["`+m.ID+`"]}`)
	if code != 200 || res[m.ID] != MarkGone {
		t.Fatalf("another machine's release: %d %v", code, res)
	}
	if rec := er.record(m.ID); !rec.Held {
		t.Fatal("released through another machine")
	}
	code, res = er.mark(t, "mac", `{"action":"release","req":"mac.1","ids":["`+m.ID+`"]}`)
	if code != 200 || res[m.ID] != MarkReleased {
		t.Fatalf("release: %d %v", code, res)
	}
	for _, bad := range []string{`{"action":"open","req":"x","ids":["` + m.ID + `"]}`, `{"action":"hold","req":"x","ids":[]}`, `{"action":"hold","ids":["x"],"extra":1}`} {
		if code, _ := er.mark(t, "mac", bad); code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, code)
		}
	}
}

func TestEntryRateLimitAndBodyCap(t *testing.T) {
	er := newEntryRig(t)
	key := er.keys["grok"]
	limited := 0
	for i := 0; i < er.lim.RequestsPerMinute+1; i++ {
		if code := postRaw(t, er, "/mcp", key, whoamiCall, map[string]string{"Accept": "application/json, text/event-stream"}); code == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 1 {
		t.Fatalf("limited %d of %d", limited, er.lim.RequestsPerMinute+1)
	}
	er.c.add(time.Minute)
	big := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"send","arguments":{"to":"muse","body":"` + strings.Repeat("a", 300<<10) + `"}}}`
	if code := postRaw(t, er, "/mcp", key, big, nil); code < 400 {
		t.Fatalf("a body past 256 KiB: %d", code)
	}
	if er.count() != 0 {
		t.Fatal("the big message was stored")
	}
}

func TestMailLogsNoSecrets(t *testing.T) {
	er := newEntryRig(t)
	er.grant("grok", "kiro-mac")
	er.grant("kiro-mac", "grok")
	s := er.session(t, er.keys["grok"])
	callTool(t, s, "send", map[string]any{"to": "kiro-mac", "subject": "日志里不该有的主题", "body": "日志里不该有的正文"})
	tok := secretSamples()["aws_access_key"]
	callTool(t, s, "send", map[string]any{"to": "kiro-mac", "body": "key " + tok})
	callTool(t, s, "inbox", map[string]any{})
	er.get(t, "/mail/v1/watch", er.tok["mac"])
	logs := er.logs.String()
	for _, secret := range []string{er.keys["grok"], er.tok["mac"], "日志里不该有", tok} {
		if strings.Contains(logs, secret) {
			t.Fatalf("the log carries %q:\n%s", secret, logs)
		}
	}
}
