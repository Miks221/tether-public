package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	_ "time/tzdata" // limits.timezone resolves without the system's zone files too

	"github.com/pelletier/go-toml/v2"
)

// DefaultMailboxPath is where `tether mailbox` looks for mailbox.toml on
// Linux; elsewhere --config is required.
const DefaultMailboxPath = "/etc/tether-mail/mailbox.toml"

// Mailbox is the whole mailbox.toml (tether mailbox serve). The mailbox
// listens on two unix sockets only: the participants' entry, which nginx
// brings the public name to, and the admin entry for the commands run on
// the mailbox's computer.
type Mailbox struct {
	Listen         MailboxListen    `toml:"listen"`
	Store          MailboxStore     `toml:"store"`
	Limits         MailboxLimits    `toml:"limits"`
	Webhooks       []MailboxWebhook `toml:"webhook"`
	CredentialsDir string           `toml:"credentials_dir"` // webhook credentials when not started by systemd ($CREDENTIALS_DIRECTORY wins)
}

// MailboxListen names the two sockets.
type MailboxListen struct {
	Socket      string `toml:"socket"`       // participants: /mcp, /mail/v1/, /healthz (mode 0660, for nginx's group)
	AdminSocket string `toml:"admin_socket"` // admin commands (mode 0600, the mailbox's own user only)
}

// MailboxStore is where the mail is kept.
type MailboxStore struct {
	Path      string `toml:"path"`       // the sqlite file
	BackupDir string `toml:"backup_dir"` // daily copies; default <dir of path>/backup
	Backups   int    `toml:"backups"`    // copies kept
	MaxBytes  int64  `toml:"max_bytes"`  // the database's used size (free pages not counted) at which send is refused
}

// MailboxLimits are the mailbox's rules in numbers.
type MailboxLimits struct {
	MaxHops               int    `toml:"max_hops"`
	SendsPerDay           int    `toml:"sends_per_day"`
	BytesPerDay           int64  `toml:"bytes_per_day"`
	WakesPerDay           int    `toml:"wakes_per_day"`
	BodyBytes             int    `toml:"body_bytes"`
	SubjectChars          int    `toml:"subject_chars"`
	RetentionDays         int    `toml:"retention_days"`
	ExpireDays            int    `toml:"expire_days"`
	LeaseSeconds          int    `toml:"lease_seconds"`
	ReplyGrantHours       int    `toml:"reply_grant_hours"`       // a reply needs no grant back this long after the first delivery
	ReplyExceptionMinutes int    `toml:"reply_exception_minutes"` // thread hands over held replies to a seat's message this long after it was sent
	ReplyExceptionMax     int    `toml:"reply_exception_max"`     // at most this many replies per seat message
	TaintHours            int    `toml:"taint_hours"`             // a machine sent cloud mail counts as cloud this long
	RequestsPerMinute     int    `toml:"requests_per_minute"`     // per key
	Timezone              string `toml:"timezone"`                // where a day starts for the daily limits
}

// MailboxWebhook wakes a cloud participant.
type MailboxWebhook struct {
	Participant string `toml:"participant"`
	Credential  string `toml:"credential"` // file name in the credentials directory: JSON {"url","bearer"}
	Proxy       string `toml:"proxy"`      // optional http://<loopback>:<port>; the environment is never read
}

// DefaultMailbox returns the built-in values (design D17).
func DefaultMailbox() Mailbox {
	return Mailbox{
		Store: MailboxStore{Backups: 3, MaxBytes: 64 << 20},
		Limits: MailboxLimits{
			MaxHops: 6, SendsPerDay: 200, BytesPerDay: 1 << 20, WakesPerDay: 50, BodyBytes: 16 << 10, SubjectChars: 120,
			RetentionDays: 30, ExpireDays: 7, LeaseSeconds: 600, ReplyGrantHours: 24, ReplyExceptionMinutes: 60,
			ReplyExceptionMax: 3, TaintHours: 24, RequestsPerMinute: 120, Timezone: "Asia/Shanghai",
		},
	}
}

// LoadMailbox reads mailbox.toml on top of DefaultMailbox and validates it;
// a missing file is an error.
func LoadMailbox(path string) (Mailbox, error) {
	m := DefaultMailbox()
	raw, err := os.ReadFile(path)
	if err != nil {
		return m, fmt.Errorf("config: %w", err)
	}
	dec := toml.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, fmt.Errorf("config: %s: %w", path, err)
	}
	if m.Store.BackupDir == "" && m.Store.Path != "" {
		m.Store.BackupDir = filepath.Join(filepath.Dir(m.Store.Path), "backup")
	}
	return m, m.Validate()
}

var credentialName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// participantName: what internal/mail accepts as a participant's name.
var participantName = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)

// Validate refuses anything but two absolute unix socket paths, an absolute
// store path and limits that make sense.
func (m Mailbox) Validate() error {
	var errs []error
	sock := func(name, p string) {
		if p == "" || !filepath.IsAbs(p) || strings.Contains(p, ":") {
			errs = append(errs, fmt.Errorf("listen.%s must be the absolute path of a unix socket, such as /run/tether-mail/mail.sock (the mailbox listens on no network address), got %q", name, p))
		}
	}
	sock("socket", m.Listen.Socket)
	sock("admin_socket", m.Listen.AdminSocket)
	if m.Listen.Socket != "" && m.Listen.Socket == m.Listen.AdminSocket {
		errs = append(errs, errors.New("listen.socket and listen.admin_socket must differ"))
	}
	if m.Store.Path == "" || !filepath.IsAbs(m.Store.Path) {
		errs = append(errs, fmt.Errorf("store.path must be an absolute path, got %q", m.Store.Path))
	}
	if m.Store.BackupDir != "" && !filepath.IsAbs(m.Store.BackupDir) {
		errs = append(errs, fmt.Errorf("store.backup_dir must be an absolute path, got %q", m.Store.BackupDir))
	}
	if m.Store.Backups < 1 || m.Store.Backups > 30 {
		errs = append(errs, fmt.Errorf("store.backups must be 1-30, got %d", m.Store.Backups))
	}
	if m.Store.MaxBytes < 1<<20 {
		errs = append(errs, fmt.Errorf("store.max_bytes must be at least 1 MiB, got %d", m.Store.MaxBytes))
	}
	if m.CredentialsDir != "" && !filepath.IsAbs(m.CredentialsDir) {
		errs = append(errs, fmt.Errorf("credentials_dir must be an absolute path, got %q", m.CredentialsDir))
	}
	l := m.Limits
	for name, v := range map[string]int64{
		"max_hops": int64(l.MaxHops), "sends_per_day": int64(l.SendsPerDay), "bytes_per_day": l.BytesPerDay, "wakes_per_day": int64(l.WakesPerDay),
		"body_bytes": int64(l.BodyBytes), "subject_chars": int64(l.SubjectChars), "retention_days": int64(l.RetentionDays),
		"expire_days": int64(l.ExpireDays), "lease_seconds": int64(l.LeaseSeconds), "reply_grant_hours": int64(l.ReplyGrantHours),
		"reply_exception_minutes": int64(l.ReplyExceptionMinutes), "reply_exception_max": int64(l.ReplyExceptionMax),
		"taint_hours": int64(l.TaintHours), "requests_per_minute": int64(l.RequestsPerMinute),
	} {
		if v <= 0 {
			errs = append(errs, fmt.Errorf("limits.%s must be positive, got %d", name, v))
		}
	}
	if l.BodyBytes > 64<<10 {
		errs = append(errs, fmt.Errorf("limits.body_bytes must be at most 65536, got %d", l.BodyBytes))
	}
	if l.ExpireDays > l.RetentionDays {
		errs = append(errs, errors.New("limits.expire_days must not exceed limits.retention_days"))
	}
	if _, err := time.LoadLocation(l.Timezone); err != nil || l.Timezone == "" {
		errs = append(errs, fmt.Errorf("limits.timezone must name a time zone such as Asia/Shanghai, got %q", l.Timezone))
	}
	seen := map[string]bool{}
	for i, w := range m.Webhooks {
		if !participantName.MatchString(w.Participant) || seen[w.Participant] {
			errs = append(errs, fmt.Errorf("webhook %d: participant must be a participant's name, once, got %q", i+1, w.Participant))
		}
		seen[w.Participant] = true
		if !credentialName.MatchString(w.Credential) {
			errs = append(errs, fmt.Errorf("webhook %d: credential must be a file name in the credentials directory, got %q", i+1, w.Credential))
		}
		if w.Proxy != "" {
			if err := checkLoopbackProxy(w.Proxy); err != nil {
				errs = append(errs, fmt.Errorf("webhook %d: %w", i+1, err))
			}
		}
	}
	return errors.Join(errs...)
}

// checkLoopbackProxy: http://<loopback IP>:<port>, nothing else.
func checkLoopbackProxy(raw string) error {
	refused := fmt.Errorf("proxy must be http:// and a loopback address and port, such as http://127.0.0.1:7890, got %q", raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return refused
	}
	if ip, err := splitLiteral(u.Host); err != nil || !loopback(ip) {
		return refused
	}
	return nil
}
