package config

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeMailbox(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mailbox.toml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const goodMailbox = `
[listen]
socket = "/run/tether-mail/mail.sock"
admin_socket = "/run/tether-mail/admin.sock"
[store]
path = "/var/lib/tether-mail/mail.db"
[[webhook]]
participant = "grok"
credential = "grok-webhook"
proxy = "http://127.0.0.1:7890"
`

func TestMailboxConfigDefaults(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the mailbox's paths are unix paths; it runs on Linux and macOS")
	}
	m, err := LoadMailbox(writeMailbox(t, goodMailbox))
	if err != nil {
		t.Fatal(err)
	}
	if m.Store.BackupDir != "/var/lib/tether-mail/backup" || m.Store.Backups != 3 || m.Store.MaxBytes != 64<<20 {
		t.Fatalf("store defaults: %+v", m.Store)
	}
	l := m.Limits
	if l.MaxHops != 6 || l.SendsPerDay != 200 || l.BytesPerDay != 1<<20 || l.WakesPerDay != 50 || l.RetentionDays != 30 ||
		l.ExpireDays != 7 || l.LeaseSeconds != 600 || l.ReplyExceptionMax != 3 || l.TaintHours != 24 || l.Timezone != "Asia/Shanghai" {
		t.Fatalf("limit defaults: %+v", l)
	}
	if len(m.Webhooks) != 1 || m.Webhooks[0].Participant != "grok" {
		t.Fatalf("webhooks: %+v", m.Webhooks)
	}
}

func TestMailboxConfigRefusesTCP(t *testing.T) {
	for name, body := range map[string]string{
		"tcp address":      strings.Replace(goodMailbox, `"/run/tether-mail/mail.sock"`, `"127.0.0.1:8080"`, 1),
		"unix: prefix":     strings.Replace(goodMailbox, `"/run/tether-mail/mail.sock"`, `"unix:/run/tether-mail/mail.sock"`, 1),
		"relative path":    strings.Replace(goodMailbox, `"/run/tether-mail/admin.sock"`, `"admin.sock"`, 1),
		"no admin socket":  strings.Replace(goodMailbox, `admin_socket = "/run/tether-mail/admin.sock"`, ``, 1),
		"same socket":      strings.Replace(goodMailbox, `"/run/tether-mail/admin.sock"`, `"/run/tether-mail/mail.sock"`, 1),
		"relative store":   strings.Replace(goodMailbox, `"/var/lib/tether-mail/mail.db"`, `"mail.db"`, 1),
		"remote proxy":     strings.Replace(goodMailbox, `"http://127.0.0.1:7890"`, `"http://10.0.0.1:7890"`, 1),
		"bad credential":   strings.Replace(goodMailbox, `"grok-webhook"`, `"../grok"`, 1),
		"unknown key":      goodMailbox + "\n[extra]\nx = 1\n",
		"bad timezone":     goodMailbox + "\n[limits]\ntimezone = \"Mars/Base\"\n",
		"zero limit":       goodMailbox + "\n[limits]\nmax_hops = 0\n",
		"duplicate wakeup": goodMailbox + "\n[[webhook]]\nparticipant = \"grok\"\ncredential = \"x\"\n",
	} {
		if _, err := LoadMailbox(writeMailbox(t, body)); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	if _, err := LoadMailbox(filepath.Join(t.TempDir(), "missing.toml")); err == nil {
		t.Fatal("a missing file was accepted")
	}
}
