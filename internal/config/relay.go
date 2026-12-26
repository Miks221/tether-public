package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/pelletier/go-toml/v2"
)

// DefaultRelayPath is where `tether relay` looks for relay.toml on Linux;
// elsewhere --config is required.
const DefaultRelayPath = "/etc/tether/relay.toml"

// Relay is the whole relay.toml: the public relay (tether relay). Its public
// endpoints listen on a unix socket or a loopback address only (the TLS front
// on the host, nginx on 443, brings the public name in), /healthz and the
// counts on another loopback address.
type Relay struct {
	Listen string `toml:"listen"` // "unix:/run/tether/relay.sock" or a loopback address and port such as 127.0.0.1:7430
	Admin  string `toml:"admin"`  // /healthz and the counts: a loopback address and port, default 127.0.0.1:7431
	Host   string `toml:"host"`   // the relay's public host name; a node signs it when it connects
	Nodes  string `toml:"nodes"`  // the roster file: one "<node id> <public key> <note>" per node allowed to connect
}

// NodeRelay is node.toml's [relay]: the relay the node connects out to. The
// node listens on nothing new for it.
type NodeRelay struct {
	URL  string `toml:"url"`  // wss://<relay host name>; empty: no relay
	Name string `toml:"name"` // the name clients show for this computer; default its host name
}

// MaxNodeName bounds a node's display name (NodeRelay.Name): it travels in
// the end-to-end handshake's N2, which holds 4 KiB.
const MaxNodeName = 64

// DefaultRelay returns the built-in relay configuration.
func DefaultRelay() Relay { return Relay{Admin: "127.0.0.1:7431"} }

// LoadRelay reads relay.toml on top of DefaultRelay and validates it. Unlike
// node.toml there are no defaults to run with: a missing file is an error.
func LoadRelay(path string) (Relay, error) {
	r := DefaultRelay()
	raw, err := os.ReadFile(path)
	if err != nil {
		return r, fmt.Errorf("config: %w", err)
	}
	if err := toml.Unmarshal(raw, &r); err != nil {
		return r, fmt.Errorf("config: %s: %w", path, err)
	}
	r.Nodes = expandPath(r.Nodes)
	return r, r.Validate()
}

// Validate enforces what the relay relies on: it listens on loopback or a
// unix socket only, knows its host name and where its roster is.
func (r Relay) Validate() error {
	var errs []error
	if err := checkRelayListen(r.Listen); err != nil {
		errs = append(errs, err)
	}
	if ip, err := splitLiteral(r.Admin); err != nil || !loopback(ip) {
		errs = append(errs, fmt.Errorf("admin must be a loopback address and port such as 127.0.0.1:7431 (only loopback serves /healthz), got %q", r.Admin))
	}
	if !validHostName(r.Host) {
		errs = append(errs, fmt.Errorf("host must be the relay's public host name, such as relay.example.com, got %q", r.Host))
	}
	if r.Nodes == "" {
		errs = append(errs, errors.New("nodes must name the roster file of the nodes allowed to connect"))
	}
	return errors.Join(errs...)
}

// UnixSocket returns the socket path when the public endpoints listen on a
// unix socket.
func (r Relay) UnixSocket() (string, bool) {
	return strings.CutPrefix(r.Listen, "unix:")
}

// checkRelayListen: unix:<absolute path>, or a literal loopback IP and a
// numeric port. Anything else would put the relay's port on a network
// where the TLS front is not the only way in.
func checkRelayListen(listen string) error {
	refused := fmt.Errorf("listen may only be a unix socket (unix:/run/tether/relay.sock) or a loopback address and port (127.0.0.1:7430), got %q", listen)
	if path, ok := strings.CutPrefix(listen, "unix:"); ok {
		if path == "" || !filepath.IsAbs(path) {
			return refused
		}
		return nil
	}
	if ip, err := splitLiteral(listen); err != nil || !loopback(ip) {
		return refused
	}
	return nil
}

// loopback: 127.0.0.0/8 or ::1, as checkLocal admits.
func loopback(ip netip.Addr) bool {
	return ip.Is4() && loopbackV4.Contains(ip) || ip == netip.IPv6Loopback()
}

// Check validates node.toml's [relay]. setup uses it before writing a URL.
func (r NodeRelay) Check() error { return r.check() }

// check validates node.toml's [relay].
func (r NodeRelay) check() error {
	var errs []error
	if r.URL != "" {
		if _, err := relayHost(r.URL); err != nil {
			errs = append(errs, err)
		}
	}
	if !validNodeName(r.Name) {
		errs = append(errs, fmt.Errorf("relay.name must be at most %d printable characters: letters, marks, digits, punctuation, symbols and the ASCII space (no full-width or other spaces, joiners or control characters)", MaxNodeName))
	}
	return errors.Join(errs...)
}

// Host is the relay's host name from URL, in lower case: what the node
// signs when it connects ("" when no relay is set).
func (r NodeRelay) Host() string {
	h, err := relayHost(r.URL)
	if err != nil {
		return ""
	}
	return h
}

// DisplayName is the name clients show for this computer: Name, or the
// host name cut to MaxNodeName characters.
func (r NodeRelay) DisplayName() string {
	if name := strings.TrimSpace(r.Name); name != "" {
		return name
	}
	h, err := os.Hostname()
	if err != nil {
		return "tether"
	}
	h = strings.Map(func(c rune) rune {
		if !unicode.IsPrint(c) {
			return -1
		}
		return c
	}, strings.TrimSpace(strings.ToValidUTF8(h, "")))
	if h == "" {
		return "tether"
	}
	if runes := []rune(h); len(runes) > MaxNodeName {
		h = string(runes[:MaxNodeName])
	}
	return h
}

// relayHost checks a relay URL: wss://, a host name and nothing else (no
// port, path, query, fragment or user info).
func relayHost(raw string) (string, error) {
	refused := fmt.Errorf("relay.url must be wss:// and the relay's host name, such as wss://relay.example.com, got %q", raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" || u.Opaque != "" || u.User != nil || u.Port() != "" || strings.HasSuffix(u.Host, ":") ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !validHostName(u.Host) {
		return "", refused
	}
	return strings.ToLower(u.Host), nil
}

// validHostName: a DNS name of letters, digits and hyphens in dot-separated
// labels of 1-63 characters whose last label is not all digits, so it is
// never read as an IP address.
func validHostName(h string) bool {
	if h == "" || len(h) > 253 {
		return false
	}
	labels := strings.Split(h, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	last := labels[len(labels)-1]
	return strings.Trim(last, "0123456789") != ""
}

// validNodeName: at most MaxNodeName characters of valid UTF-8, every one
// printable as unicode.IsPrint has it ("" picks the host name). Pairing
// links carry the name, and devices take no other (identity.ParsePairLink,
// web/app/relay.js).
func validNodeName(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxNodeName {
		return false
	}
	return strings.IndexFunc(s, func(c rune) bool { return !unicode.IsPrint(c) }) < 0
}
