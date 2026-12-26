package main

// Remote mode: with --node URL (or $TETHER_NODE) a client verb runs on the
// node of another computer, through internal/client and that node's tailnet
// entry: the hellos (version negotiation, the node's id, checked against
// nodes.json before anything else is sent), one request signed for that
// node with this device's Ed25519 identity (identity.json in the config
// directory, written by `tether init`), the node's response, close.
// `tether pair --node URL --code CODE` enrols the identity first through
// POST /pair. With --relay / --node-id (or $TETHER_RELAY, $TETHER_NODE_ID)
// the verb reaches a node through its relay instead, end to end with the
// key `tether pair --link -` recorded. Nothing here is logged; message
// text, pairing codes, links and keys only travel to the node, and plain
// http:// only to a tailnet or loopback address.

import (
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/client"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const nodeEnv = "TETHER_NODE"

// Time limits of the remote mode (variables so tests can shorten them).
var (
	// remoteDialTimeout covers connecting, TLS, the WebSocket upgrade and the
	// hello exchange, or a whole POST /pair.
	remoteDialTimeout = 30 * time.Second
	// remoteCallTimeout is one request's, as cliTimeout on the local entry
	// (the node gives a remote action up to 60 s).
	remoteCallTimeout = cliTimeout
)

// remoteRoots replaces the system certificate pool (tests only).
var remoteRoots *x509.CertPool

// relayDialBase is where a dial through the relay at host goes instead of
// wss://host (tests only).
var relayDialBase func(host string) string

// helloVersions are the protocol versions the CLI's hello lists (a test
// replaces them to stand in for an older tether).
var helloVersions = []int{protocol.Version}

// remoteOptions are the remote mode's client settings for this device's
// identity id, with pins as the record of which node is at which URL.
func remoteOptions(id *identity.Identity, pins client.Pins) client.Options {
	return client.Options{
		Identity:    id,
		Pins:        pins,
		Software:    "tether-cli/" + version,
		Versions:    helloVersions,
		DialTimeout: remoteDialTimeout,
		CallTimeout: remoteCallTimeout,
		Roots:       remoteRoots,
		RelayBase:   relayDialBase,
	}
}

// deviceIdentity loads the identity `tether init` wrote next to node.toml.
func deviceIdentity(cfg config.Node) (*identity.Identity, error) {
	path := cfg.IdentityPath()
	id, err := identity.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("no device identity at %s: run tether init first", path)
	}
	if err != nil {
		return nil, fmt.Errorf("device identity %s: %w", path, err)
	}
	return id, nil
}

// --- pairing ---------------------------------------------------------------

var pairCodePattern = regexp.MustCompile(`^[0-9]{8}$`)

// validDeviceName is the node's rule for device names: at most 64
// characters, no control characters.
func validDeviceName(s string) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > 64 {
		return false
	}
	return strings.IndexFunc(s, unicode.IsControl) < 0
}

// hostName is the default device name: this computer's host name, cut to
// what the node accepts ("" lets the node pick its default).
func hostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	h = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.TrimSpace(strings.ToValidUTF8(h, "")))
	return clip(h, 64)
}

// pairRemote enrols id with the node at base using a one-time code. The
// answer is the node's {device_id, grants, node_id}; node is its node_id.
func pairRemote(base *url.URL, code string, id *identity.Identity, name string) (answer json.RawMessage, node string, err error) {
	return client.Pair(base, code, name, remoteOptions(id, nil))
}

// --- requests --------------------------------------------------------------

// callRemote runs one action on the node at base, signed with this
// device's identity for the node recorded for base in nodes.json.
func callRemote(cfg config.Node, base *url.URL, action string, args any) (json.RawMessage, error) {
	id, err := deviceIdentity(cfg)
	if err != nil {
		return nil, err
	}
	s, err := client.DialTailnet(base, remoteOptions(id, nodesFile(cfg.NodesPath())))
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.Call(action, args)
}

// callRelay runs one action on the node with nodeID ("" for the only one)
// that nodes.json records through the relay at host ("" for any), end to
// end with the key recorded for it.
func callRelay(cfg config.Node, host, nodeID, action string, args any) (json.RawMessage, error) {
	node, err := relayNode(cfg.NodesPath(), host, nodeID)
	if err != nil {
		return nil, err
	}
	id, err := deviceIdentity(cfg)
	if err != nil {
		return nil, err
	}
	s, err := client.DialRelay(node, remoteOptions(id, nil))
	if err != nil {
		return nil, err
	}
	defer s.Close()
	return s.Call(action, args)
}
