package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestNodeMailSection(t *testing.T) {
	var m NodeMail
	if m.Enabled() || m.Wake() != "confirm" || m.Wakes() != 50 || m.Confirms() != 6 {
		t.Fatalf("defaults: %v %s %d %d", m.Enabled(), m.Wake(), m.Wakes(), m.Confirms())
	}
	for _, ok := range []string{"https://mail.example.com", "https://mail.example.com/", "http://127.0.0.1:8080"} {
		if err := (NodeMail{URL: ok}).check(); err != nil {
			t.Fatalf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"http://mail.example.com", "https://mail.example.com/mcp", "https://u@mail.example.com",
		"https://mail.example.com?x=1", "wss://mail.example.com", "mail.example.com", "https://"} {
		if err := (NodeMail{URL: bad}).check(); err == nil {
			t.Fatalf("%s accepted", bad)
		}
	}
	if (NodeMail{CloudWake: "always"}).check() == nil || (NodeMail{CloudWake: "off"}).check() != nil {
		t.Fatal("cloud_wake is confirm or off")
	}
	if (NodeMail{WakesPerDay: -1}).check() == nil || (NodeMail{CloudConfirmsPerDay: -1}).check() == nil {
		t.Fatal("a negative limit accepted")
	}
	if got := (NodeMail{URL: "https://mail.example.com/"}).MailBase(); got != "https://mail.example.com" {
		t.Fatalf("base %q", got)
	}

	p := filepath.Join(t.TempDir(), "node.toml")
	raw := `[mail]
url = 'https://mail.example.com'
watch_token_file = '~/fixture-watch.token'
cloud_wake = 'off'
wakes_per_day = 7`
	if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Mail.Enabled() || c.Mail.Wake() != "off" || c.Mail.Wakes() != 7 || c.Mail.Confirms() != 6 {
		t.Fatalf("[mail]: %+v", c.Mail)
	}
	if c.MailWatchTokenPath() != filepath.Join(home(), "fixture-watch.token") {
		t.Fatalf("watch token path %q", c.MailWatchTokenPath())
	}
	if c.MailSeatsPath() != filepath.Join(c.Paths.Config, "mail", "seats.json") || c.MailWakePath() != filepath.Join(c.Paths.State, "mail-wake.json") {
		t.Fatalf("default paths %q %q", c.MailSeatsPath(), c.MailWakePath())
	}
	if err := os.WriteFile(p, []byte("[mail]\nurl = 'http://mail.example.com'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Fatal("a plain http mailbox URL was accepted")
	}
}
