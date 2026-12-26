package config

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
)

// NodeMail is node.toml's [mail]: the mailbox this computer's seats use.
// The node pulls and listens on nothing new: it long-polls the mailbox's
// watch endpoint with this computer's watch token, asks the owner about
// held cloud mail and wakes idle Kiro seats.
type NodeMail struct {
	URL                 string `toml:"url"`                    // https://<mailbox host>; empty: no mailbox
	WatchTokenFile      string `toml:"watch_token_file"`       // default <config>/mail/watch.token
	SeatsFile           string `toml:"seats_file"`             // default <config>/mail/seats.json
	CloudWake           string `toml:"cloud_wake"`             // confirm (default) or off
	WakesPerDay         int    `toml:"wakes_per_day"`          // per seat, default 50
	CloudConfirmsPerDay int    `toml:"cloud_confirms_per_day"` // per seat, default 6
}

// Enabled: a mailbox is configured.
func (m NodeMail) Enabled() bool { return m.URL != "" }

// Wake reports whether held cloud mail is asked about (confirm) or left
// alone (off).
func (m NodeMail) Wake() string {
	if m.CloudWake == "" {
		return "confirm"
	}
	return m.CloudWake
}

// Wakes is the daily wake limit per seat.
func (m NodeMail) Wakes() int {
	if m.WakesPerDay <= 0 {
		return 50
	}
	return m.WakesPerDay
}

// Confirms is the daily limit of confirmation requests per seat.
func (m NodeMail) Confirms() int {
	if m.CloudConfirmsPerDay <= 0 {
		return 6
	}
	return m.CloudConfirmsPerDay
}

func (m NodeMail) check() error {
	var errs []error
	if m.URL != "" {
		if err := checkMailURL(m.URL); err != nil {
			errs = append(errs, err)
		}
	}
	if w := m.CloudWake; w != "" && w != "confirm" && w != "off" {
		errs = append(errs, fmt.Errorf("mail.cloud_wake must be confirm or off, got %q", w))
	}
	if m.WakesPerDay < 0 || m.CloudConfirmsPerDay < 0 {
		errs = append(errs, errors.New("mail.wakes_per_day and mail.cloud_confirms_per_day must be positive"))
	}
	return errors.Join(errs...)
}

// checkMailURL: https:// and a host name and nothing else; http:// only to
// a loopback address (tests and a local mailbox).
func checkMailURL(raw string) error {
	refused := fmt.Errorf("mail.url must be https:// and the mailbox's host name, such as https://mail.example.com, got %q", raw)
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.Host == "" {
		return refused
	}
	switch u.Scheme {
	case "https":
		if u.Port() == "" && !validHostName(u.Hostname()) {
			return refused
		}
	case "http":
		if ip, err := splitLiteral(u.Host); err != nil || !loopback(ip) {
			return refused
		}
	default:
		return refused
	}
	return nil
}

// MailDir holds this computer's seat keys and watch token.
func (n Node) MailDir() string { return filepath.Join(n.Paths.Config, "mail") }

// MailWatchTokenPath is the watch token's file.
func (n Node) MailWatchTokenPath() string {
	if n.Mail.WatchTokenFile != "" {
		return n.Mail.WatchTokenFile
	}
	return filepath.Join(n.MailDir(), "watch.token")
}

// MailSeatsPath is seats.json.
func (n Node) MailSeatsPath() string {
	if n.Mail.SeatsFile != "" {
		return n.Mail.SeatsFile
	}
	return filepath.Join(n.MailDir(), "seats.json")
}

// MailWakePath is the state the node keeps about wakes and confirmations.
func (n Node) MailWakePath() string { return filepath.Join(n.Paths.State, "mail-wake.json") }

// MailBase is the mailbox's base URL without a trailing slash.
func (m NodeMail) MailBase() string { return strings.TrimRight(m.URL, "/") }
