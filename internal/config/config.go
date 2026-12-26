// Package config loads node.toml. Paths are expanded (~ and $ENV) at load time
// so the rest of the program only sees absolute paths.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Miks221/tether-public/internal/update"
)

// Node is the whole node.toml.
type Node struct {
	Listen      Listen      `toml:"listen"`
	Paths       Paths       `toml:"paths"`
	Cursor      Cursor      `toml:"cursor"`
	Policy      Policy      `toml:"policy"`
	FSFind      FSFind      `toml:"fs_find"`
	Models      []Model     `toml:"models"`
	Suggest     Suggest     `toml:"suggest"`
	Relay       NodeRelay   `toml:"relay"` // the relay to connect out to (relay.go)
	Codex       Codex       `toml:"codex"`
	Kiro        Kiro        `toml:"kiro"`
	DSH         DSH         `toml:"dsh"`
	Antigravity Antigravity `toml:"antigravity"`
	Claude      Claude      `toml:"claude"`
	Workspace   Workspace   `toml:"workspace"`
	LoginSync   LoginSync   `toml:"login_sync"`
	Push        Push        `toml:"push"`
	Mail        NodeMail    `toml:"mail"` // the mailbox this computer's seats use (mail.go)
	Usage       Usage       `toml:"usage"`
	Update      Update      `toml:"update"`
	Origin      Origin      `toml:"origin"`
}

// Origin is what an agent conversation may answer for a conversation it
// started. MCPAllow lists MCP tools as "server/tool"; a bare server is not
// enough.
type Origin struct {
	MCPAllow []string `toml:"mcp_allow"`
}

var mcpAllowPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}/[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// Allowed splits MCPAllow into the entries kept and those ignored.
func (o Origin) Allowed() (keep, ignored []string) {
	for _, e := range o.MCPAllow {
		if e = strings.TrimSpace(e); mcpAllowPattern.MatchString(e) {
			keep = append(keep, e)
		} else {
			ignored = append(ignored, e)
		}
	}
	return keep, ignored
}

// Usage is how much of each host is left. Both switches stay off until the
// owner turns them on: Codex's relay token is never read while Relay is
// false, and DeepSeek's key is never read while KeyFile is empty.
type Usage struct {
	Codex UsageCodex `toml:"codex"`
	DSH   UsageDSH   `toml:"dsh"`
}

// UsageCodex: relay asks the owner's OpenAI-compatible relay (magpie, or
// the billing endpoints) with that provider's token. Off, Codex usage is
// the local rollout's rate limits and the token fields are not decoded.
type UsageCodex struct {
	Relay bool `toml:"relay"`
}

// UsageDSH is the DeepSeek key file for GET /user/balance. Empty skips DSH.
// On Unix the file is refused when the group or others can read it.
type UsageDSH struct {
	KeyFile string `toml:"key_file"`
}

// Update is the signed self-update channel. Enabled nil means on: a
// missing key stays on, because an absent bool would otherwise read false.
type Update struct {
	Enabled          *bool    `toml:"enabled"`
	URL              string   `toml:"url"`
	Mirrors          []string `toml:"mirrors"`
	CheckInterval    string   `toml:"check_interval"`
	CodesignIdentity string   `toml:"codesign_identity"`
}

// On reports whether checks and installs run. Missing is on.
func (u Update) On() bool { return u.Enabled == nil || *u.Enabled }

// Every is how often a check runs after the first. Empty is 6h.
func (u Update) Every() time.Duration {
	if u.CheckInterval == "" {
		return 6 * time.Hour
	}
	d, err := time.ParseDuration(u.CheckInterval)
	if err != nil {
		return 6 * time.Hour
	}
	return d
}

// LoginSync controls local desktop-to-CLI credentials, independently opt-in.
type LoginSync struct {
	Interval string       `toml:"interval"`
	Cursor   LoginSyncApp `toml:"cursor"`
	Kiro     LoginSyncApp `toml:"kiro"`
}

type LoginSyncApp struct {
	Enabled      bool   `toml:"enabled"`
	DesktopStore string `toml:"desktop_store"`
	CLIStore     string `toml:"cli_store"`
}

func (s LoginSync) Enabled() bool { return s.Cursor.Enabled || s.Kiro.Enabled }

func (s LoginSync) Every() time.Duration {
	if s.Interval == "" {
		return time.Minute
	}
	d, _ := time.ParseDuration(s.Interval)
	return d
}

// Push: Web Push to the PWA when a confirmation request arrives or settles.
// Needs `tether push init` (the VAPID key pair) once.
type Push struct {
	Enabled bool   `toml:"enabled"`
	Subject string `toml:"subject"` // https URL or mailto address the push services may contact; default https://<relay host>
}

// Workspace: the folder cursor.open, codex.open and kiro.open open when
// the caller gives none; empty = they need a folder.
type Workspace struct {
	Default string `toml:"default"`
}

// Kiro: Kiro's agent (Agent Focus). History works once Home holds Kiro's
// session store; live actions once tether's bridge extension is installed
// in Kiro (tether kiro bridge install), unless Disabled.
type Kiro struct {
	Disabled   bool   `toml:"disabled"`
	Home       string `toml:"home"`       // default ~/.kiro
	Executable string `toml:"executable"` // Kiro's command line, to install the bridge; empty = the standard install's
}

// DSH is DeepSeek Harness in any of its desktop shells (stable, beta, next).
// Live actions need tether's bridge in the profile (tether dsh bridge install)
// and a restart of DSH, unless Disabled. Home defaults to ~/.dsh (beta is
// ~/.dsh-beta); profile defaults to desktop.
type DSH struct {
	Disabled   bool   `toml:"disabled"`
	Home       string `toml:"home"`
	Profile    string `toml:"profile"`
	Executable string `toml:"executable"`
}

// Antigravity is Google's agent IDE. The list, and a read while its local
// language_server hub is unreachable, use the databases under DataDir.
// Sends and other live actions need the hub. Enabled false turns the host
// off. DataDir defaults to ~/.gemini/antigravity. Enabled is a pointer so a
// [antigravity] table that only sets data_dir does not turn the host off
// (go-toml zeroes missing keys).
type Antigravity struct {
	Enabled *bool  `toml:"enabled"`
	DataDir string `toml:"data_dir"`
}

// On is whether the Antigravity host is enabled. Missing or nil is on.
func (a Antigravity) On() bool {
	return a.Enabled == nil || *a.Enabled
}

func (a Antigravity) Dir() string {
	if a.DataDir != "" {
		return a.DataDir
	}
	return filepath.Join(home(), ".gemini", "antigravity")
}

type Claude struct {
	Disabled   bool   `toml:"disabled"`
	Home       string `toml:"home"`
	Executable string `toml:"executable"`
	Magpie     string `toml:"magpie"`
}

// Codex: the Codex desktop app. Its actions work once Home holds Codex's
// state database, unless Disabled.
type Codex struct {
	Disabled   bool   `toml:"disabled"`
	Home       string `toml:"home"`       // default $CODEX_HOME, else ~/.codex
	Executable string `toml:"executable"` // codex CLI for new conversations; empty = the one Codex desktop ships
}

// Listen: where node accepts connections. Tailnet is the only non-loopback
// address allowed; anything else is refused at startup.
type Listen struct {
	Tailnet string `toml:"tailnet"`  // e.g. "100.64.0.9:7420"; empty = tailnet entry disabled
	Local   string `toml:"local"`    // loopback entry for hooks, CLI and the patch bridge (token auth), default 127.0.0.1:7421
	TLSCert string `toml:"tls_cert"` // certificate from `tailscale cert`; empty = plain HTTP on the tailnet entry
	TLSKey  string `toml:"tls_key"`  // key file belonging to TLSCert
}

// Paths: config and state directories.
type Paths struct {
	Config string `toml:"config"` // default ~/.config/tether
	State  string `toml:"state"`  // default ~/.local/state/tether
}

// Cursor: how to find and launch Cursor on this device.
type Cursor struct {
	Executable  string     `toml:"executable"`
	Workspaces  []string   `toml:"workspaces"`
	DebugPort   int        `toml:"debug_port"`   // --remote-debugging-port on 127.0.0.1; 0 (default) = do not pass: any local process can drive Cursor through it
	StateDB     string     `toml:"state_db"`     // path to state.vscdb; empty = platform default
	Version     string     `toml:"version"`      // adapter version to use, e.g. "3.23.12"; empty = detect
	Watch       bool       `toml:"watch"`        // relaunch Cursor whenever it is not running; off by default
	PatchBridge bool       `toml:"patch_bridge"` // expect the bypass script to connect
	Cards       []CardRule `toml:"cards"`        // added to the adapter's card table, checked before it
	// Molten: recognise and drive the Molten Agents Window (MoltenEnabled;
	// unset = on). Off keeps only the exit guard for Molten conversations.
	Molten *bool `toml:"molten"`
	// Experimental: attaching to an idle desktop session may continue an
	// active goal. Disabled unless explicitly selected on this computer.
	MoltenDesktopActivity bool `toml:"molten_desktop_activity"`
	// MoltenDaemonDir overrides the Molten daemon root; it must lie under
	// the home directory, and node checks its name, owner and mode.
	MoltenDaemonDir string `toml:"molten_daemon_dir"`
}

// MoltenEnabled is [cursor] molten, on unless set to false.
func (c Cursor) MoltenEnabled() bool { return c.Molten == nil || *c.Molten }

// DebugPortWarning is what the node log and `tether cursor verify` say while
// cursor.debug_port is set.
const DebugPortWarning = "cursor.debug_port is set: any local process can drive Cursor through its debug port; unless a tool needs it, remove it from node.toml and restart tether and Cursor"

// CardRule classifies an error card, dialog or approval request
// ([[cursor.cards]] in node.toml). A card matches when Text matches its text
// and it shows one of Buttons; empty fields match anything, but a rule needs
// at least one of text, buttons or both. Labels are exact button texts.
type CardRule struct {
	Class   string   `toml:"class"`   // network | stopped | quota | billing | model-terms | approval | unknown
	Text    string   `toml:"text"`    // Go regular expression over the card text, e.g. "(?i)terms of use"
	Buttons []string `toml:"buttons"` // the card must show one of these labels
	Accept  []string `toml:"accept"`  // pressed to resume / accept / allow (network, model-terms, approval only)
	Reject  []string `toml:"reject"`  // pressed to refuse (model-terms, approval only)
	Both    bool     `toml:"both"`    // the card must show one accept and one reject label
}

// Duration is a TOML duration string, for example "3s".
type Duration time.Duration

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(string(text))
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Policy: automatic interruption handling. The auto-resume switch itself is
// runtime state (policy.json), flipped from a device; these are its limits.
type Policy struct {
	ModelTermsGrace      Duration `toml:"model_terms_grace"`       // time for another handler to remove the agreement
	NetworkResumeLimit   int      `toml:"network_resume_limit"`    // max automatic Resume / 继续 while auto-resume is off: per turn in Cursor, in a row in Kiro; default 3
	AutoAcceptModelTerms bool     `toml:"auto_accept_model_terms"` // click accept on model agreement dialogs
	AutoContinueOnStop   bool     `toml:"auto_continue_on_stop"`   // wire stop-hook followup once 0.2 is measured
	AutoResumeLimit      int      `toml:"auto_resume_limit"`       // auto-resume on: attempts in a row per Cursor conversation; default 30
	AutoResumeHourly     int      `toml:"auto_resume_hourly"`      // auto-resume on: automatic actions per hour on this computer; default 60
}

// FSFind: the read-only file search; disabled unless roots are configured.
type FSFind struct {
	Roots      []string `toml:"roots"`
	MaxResults int      `toml:"max_results"` // default 200
}

// Model is one OpenAI-compatible vendor. KeyFile must be a 0600 file; the key
// itself is never stored in config.
type Model struct {
	Name    string `toml:"name"`
	BaseURL string `toml:"base_url"`
	KeyFile string `toml:"key_file"`
	Default bool   `toml:"default"`
}

// Suggest is reply.suggest. While Enable is false the action is unsupported
// and the key file is not opened. Model names a [[models]] entry; empty uses
// the one with default = true. Hosts empty means every host.
type Suggest struct {
	Enable     bool     `toml:"enable"`
	Model      string   `toml:"model"`
	ModelID    string   `toml:"model_id"`
	NoThinking bool     `toml:"no_thinking"`
	Hosts      []string `toml:"hosts"`
}

// SuggestModel is the [[models]] entry [suggest] points at.
func (n Node) SuggestModel() (Model, bool) {
	if n.Suggest.Model != "" {
		for _, m := range n.Models {
			if m.Name == n.Suggest.Model {
				return m, true
			}
		}
		return Model{}, false
	}
	for _, m := range n.Models {
		if m.Default {
			return m, true
		}
	}
	return Model{}, false
}

// DefaultPath is where `tether` looks for node.toml.
func DefaultPath() string { return filepath.Join(home(), ".config", "tether", "node.toml") }

// ResolvePath picks the config file: an explicit flag value, then
// $TETHER_CONFIG, then DefaultPath.
func ResolvePath(flagValue string) string {
	if flagValue != "" {
		return expandPath(flagValue)
	}
	if env := os.Getenv("TETHER_CONFIG"); env != "" {
		return expandPath(env)
	}
	return DefaultPath()
}

// Runtime file locations derived from Paths.

func (n Node) LocalTokenPath() string     { return filepath.Join(n.Paths.State, "local.token") }
func (n Node) EventsDir() string          { return filepath.Join(n.Paths.State, "events") }
func (n Node) LogPath() string            { return filepath.Join(n.Paths.State, "node.log") }
func (n Node) HeartbeatPath() string      { return filepath.Join(n.Paths.State, "heartbeat") }
func (n Node) UpdatePath() string         { return filepath.Join(n.Paths.State, "update.json") }
func (n Node) CursorHoldPath() string     { return filepath.Join(n.Paths.State, "cursor-hold.json") }
func (n Node) DaemonLogPath() string      { return filepath.Join(n.Paths.State, "daemon.log") }
func (n Node) NodeOutPath() string        { return filepath.Join(n.Paths.State, "node.out.log") }
func (n Node) PatchBackupDir() string     { return filepath.Join(n.Paths.State, "patch-backup") }
func (n Node) IdentityPath() string       { return filepath.Join(n.Paths.Config, "identity.json") }
func (n Node) DevicesPath() string        { return filepath.Join(n.Paths.Config, "devices.json") }
func (n Node) NodesPath() string          { return filepath.Join(n.Paths.Config, "nodes.json") }
func (n Node) NoncesPath() string         { return filepath.Join(n.Paths.Config, "nonces.log") }
func (n Node) BridgeKeyPath() string      { return filepath.Join(n.Paths.Config, "bridge.key") }
func (n Node) MoltenLoginKeyPath() string { return filepath.Join(n.Paths.Config, "molten-login.key") }
func (n Node) CursorPatchPath() string    { return filepath.Join(n.Paths.Config, "cursor-patch.json") }
func (n Node) KiroBridgeKeyPath() string  { return filepath.Join(n.Paths.Config, "kiro-bridge.key") }
func (n Node) DSHBridgeKeyPath() string   { return filepath.Join(n.Paths.Config, "dsh-bridge.key") }
func (n Node) QueueDir() string           { return filepath.Join(n.Paths.Config, "queue") }
func (n Node) ConfirmsPath() string       { return filepath.Join(n.Paths.State, "confirms.json") }
func (n Node) NoticesPath() string        { return filepath.Join(n.Paths.State, "notices.json") }
func (n Node) SharesPath() string         { return filepath.Join(n.Paths.State, "shares.json") }
func (n Node) OriginsPath() string        { return filepath.Join(n.Paths.State, "origins.json") }
func (n Node) VAPIDPath() string          { return filepath.Join(n.Paths.Config, "vapid.json") }
func (n Node) PushSubsPath() string       { return filepath.Join(n.Paths.Config, "push.json") }
func (n Node) PasskeysPath() string       { return filepath.Join(n.Paths.Config, "passkeys.json") }
func (n Node) PluginsDir() string         { return filepath.Join(n.Paths.Config, "plugins") }
func (n Node) PluginsIndexPath() string   { return filepath.Join(n.Paths.Config, "plugins.json") }
func (n Node) PolicyPath() string         { return filepath.Join(n.Paths.Config, "policy.json") }
func (n Node) ApprovalSwitchPath() string {
	return filepath.Join(n.Paths.Config, "approval.json")
}
func (n Node) ApprovalsPath() string { return filepath.Join(n.Paths.State, "approvals.json") }
func (n Node) ApprovalReadmePath() string {
	return filepath.Join(n.Paths.Config, "README-tether-security.txt")
}
func (n Node) UsageCachePath() string { return filepath.Join(n.Paths.State, "usage-cache.json") }
func (n Node) UploadsDir() string     { return filepath.Join(n.Paths.State, "uploads") }
func (n Node) PluginStateDir(id string) string {
	return filepath.Join(n.Paths.State, "plugins", id)
}

// ReadKeyFile reads a 32-byte key stored as hex (bridge.key).
func ReadKeyFile(path string) ([]byte, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(strings.TrimSpace(string(raw)))
	if err != nil || len(key) != 32 {
		return nil, fmt.Errorf("config: %s is not a 32-byte hex key", filepath.Base(path))
	}
	return key, nil
}

// Default returns the built-in configuration.
func Default() Node {
	return Node{
		LoginSync: LoginSync{Interval: "60s"},
		Listen:    Listen{Local: "127.0.0.1:7421"},
		Paths:     Paths{Config: filepath.Join(home(), ".config", "tether"), State: filepath.Join(home(), ".local", "state", "tether")},
		Policy:    Policy{NetworkResumeLimit: 3, ModelTermsGrace: Duration(3 * time.Second), AutoResumeLimit: 30, AutoResumeHourly: 60},
		FSFind:    FSFind{MaxResults: 200},
	}
}

// Load reads path on top of Default(). A missing file yields the defaults and
// os.ErrNotExist so callers can decide whether that is acceptable.
func Load(path string) (Node, error) {
	n := Default()
	raw, err := os.ReadFile(path)
	if err != nil {
		return n, err
	}
	if err := toml.Unmarshal(raw, &n); err != nil {
		return n, fmt.Errorf("config: %s: %w", path, err)
	}
	n.expand()
	return n, n.Validate()
}

func (n *Node) expand() {
	n.LoginSync.Cursor.DesktopStore = expandPath(n.LoginSync.Cursor.DesktopStore)
	n.LoginSync.Cursor.CLIStore = expandPath(n.LoginSync.Cursor.CLIStore)
	n.LoginSync.Kiro.DesktopStore = expandPath(n.LoginSync.Kiro.DesktopStore)
	n.LoginSync.Kiro.CLIStore = expandPath(n.LoginSync.Kiro.CLIStore)
	n.Paths.Config = expandPath(n.Paths.Config)
	n.Paths.State = expandPath(n.Paths.State)
	n.Cursor.Executable = expandPath(n.Cursor.Executable)
	n.Cursor.StateDB = expandPath(n.Cursor.StateDB)
	n.Cursor.MoltenDaemonDir = expandHome(n.Cursor.MoltenDaemonDir)
	for i := range n.Cursor.Workspaces {
		n.Cursor.Workspaces[i] = expandPath(n.Cursor.Workspaces[i])
	}
	for i := range n.FSFind.Roots {
		n.FSFind.Roots[i] = expandPath(n.FSFind.Roots[i])
	}
	for i := range n.Models {
		n.Models[i].KeyFile = expandPath(n.Models[i].KeyFile)
	}
	n.Claude.Home = expandPath(n.Claude.Home)
	n.Claude.Executable = expandPath(n.Claude.Executable)
	n.Claude.Magpie = expandPath(n.Claude.Magpie)
	n.Codex.Home = expandPath(n.Codex.Home)
	n.Codex.Executable = expandPath(n.Codex.Executable)
	n.Kiro.Home = expandPath(n.Kiro.Home)
	n.Kiro.Executable = expandPath(n.Kiro.Executable)
	n.DSH.Home = expandPath(n.DSH.Home)
	n.DSH.Executable = expandPath(n.DSH.Executable)
	n.Antigravity.DataDir = expandPath(n.Antigravity.DataDir)
	n.Workspace.Default = expandPath(n.Workspace.Default)
	n.Listen.TLSCert = expandPath(n.Listen.TLSCert)
	n.Listen.TLSKey = expandPath(n.Listen.TLSKey)
	n.Mail.WatchTokenFile = expandPath(n.Mail.WatchTokenFile)
	n.Mail.SeatsFile = expandPath(n.Mail.SeatsFile)
	n.Usage.DSH.KeyFile = expandPath(n.Usage.DSH.KeyFile)
}

// Validate enforces the invariants the rest of the program relies on.
func (n Node) Validate() error {
	var errs []error
	if n.LoginSync.Every() < 10*time.Second {
		errs = append(errs, errors.New("login_sync.interval must be a duration of at least 10s"))
	}
	if n.Listen.Local != "" {
		if err := checkLocal(n.Listen.Local); err != nil {
			errs = append(errs, err)
		}
	}
	if n.Listen.Tailnet != "" {
		if err := checkTailnet(n.Listen.Tailnet); err != nil {
			errs = append(errs, err)
		}
	}
	if (n.Listen.TLSCert == "") != (n.Listen.TLSKey == "") {
		errs = append(errs, errors.New("listen.tls_cert and listen.tls_key must be set together"))
	}
	if n.Policy.ModelTermsGrace < 0 || time.Duration(n.Policy.ModelTermsGrace) > time.Minute {
		errs = append(errs, errors.New("policy.model_terms_grace must be between 0s and 1m"))
	}
	if n.Policy.NetworkResumeLimit < 0 {
		errs = append(errs, errors.New("policy.network_resume_limit must be >= 0"))
	}
	if n.Policy.AutoResumeLimit < 1 || n.Policy.AutoResumeLimit > 1000 {
		errs = append(errs, errors.New("policy.auto_resume_limit must be between 1 and 1000"))
	}
	if n.Policy.AutoResumeHourly < 1 || n.Policy.AutoResumeHourly > 1000 {
		errs = append(errs, errors.New("policy.auto_resume_hourly must be between 1 and 1000"))
	}
	if p := n.DSH.Profile; p != "" && !dshProfileName.MatchString(p) {
		errs = append(errs, errors.New("dsh.profile must be a profile name such as desktop"))
	}
	if n.Cursor.DebugPort < 0 || n.Cursor.DebugPort > 65535 {
		errs = append(errs, errors.New("cursor.debug_port out of range"))
	}
	if d := n.Cursor.MoltenDaemonDir; d != "" {
		if err := checkUnderHome(d); err != nil {
			errs = append(errs, fmt.Errorf("cursor.molten_daemon_dir %w", err))
		}
	}
	if s := n.Push.Subject; s != "" && !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "mailto:") {
		errs = append(errs, errors.New("push.subject must be an https URL or a mailto address"))
	}
	defaults := 0
	for _, m := range n.Models {
		if m.Name == "" || m.BaseURL == "" || m.KeyFile == "" {
			errs = append(errs, fmt.Errorf("models: %q needs name, base_url and key_file", m.Name))
		}
		if m.BaseURL != "" && !allowedModelURL(m.BaseURL) {
			errs = append(errs, fmt.Errorf("models: %q base_url must be https (or loopback http)", m.Name))
		}
		if m.Default {
			defaults++
		}
	}
	if defaults > 1 {
		errs = append(errs, errors.New("models: more than one default"))
	}
	if n.Suggest.Enable {
		if strings.TrimSpace(n.Suggest.ModelID) == "" {
			errs = append(errs, errors.New("suggest: model_id is required"))
		}
		if _, ok := n.SuggestModel(); !ok {
			errs = append(errs, errors.New("suggest: needs a [[models]] entry"))
		}
		for _, h := range n.Suggest.Hosts {
			switch h {
			case "cursor", "codex", "kiro", "dsh", "antigravity":
			default:
				errs = append(errs, fmt.Errorf("suggest: host %q is not cursor, codex, kiro, dsh or antigravity", h))
			}
		}
	}
	if err := n.Relay.check(); err != nil {
		errs = append(errs, err)
	}
	if err := n.Mail.check(); err != nil {
		errs = append(errs, err)
	}
	if n.Update.CheckInterval != "" {
		d, err := time.ParseDuration(n.Update.CheckInterval)
		if err != nil || d < time.Hour || d > 7*24*time.Hour {
			errs = append(errs, errors.New("update.check_interval must be between 1h and 168h"))
		}
	}
	if err := update.ValidBase(n.Update.URL); err != nil {
		errs = append(errs, errors.New("update.url must be https and end with /"))
	}
	for _, m := range n.Update.Mirrors {
		if err := update.ValidBase(m); err != nil {
			errs = append(errs, errors.New("update.mirrors must be https and end with /"))
			break
		}
	}
	if id := n.Update.CodesignIdentity; id != "" && (len(id) > 128 || strings.ContainsAny(id, "\r\n") || strings.HasPrefix(id, "-")) {
		errs = append(errs, errors.New("update.codesign_identity is not a signing identity"))
	}
	return errors.Join(errs...)
}

var (
	loopbackV4     = netip.MustParsePrefix("127.0.0.0/8")
	tailnetV4      = netip.MustParsePrefix("100.64.0.0/10") // the CGNAT range Tailscale hands out
	dshProfileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// allowedModelURL is https, or http whose parsed hostname is exactly
// 127.0.0.1, localhost, or ::1. Userinfo is refused. A prefix of those names
// is not enough.
func allowedModelURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return true
		}
	}
	return false
}

// checkLocal: listen.local is a literal loopback IP (127.0.0.0/8 or ::1)
// and a numeric port. Host names are refused: net.Listen would resolve
// them, and the CLI and hooks send the loopback token to that address.
func checkLocal(addr string) error {
	ip, err := splitLiteral(addr)
	if err != nil {
		return fmt.Errorf("listen.local %w; use a loopback IP and port such as 127.0.0.1:7421", err)
	}
	if !(ip.Is4() && loopbackV4.Contains(ip)) && ip != netip.IPv6Loopback() {
		return fmt.Errorf("listen.local must be a loopback address (127.0.0.0/8 or [::1]), got %q", addr)
	}
	return nil
}

// checkTailnet: listen.tailnet is a literal IPv4 address in 100.64.0.0/10
// and a numeric port.
func checkTailnet(addr string) error {
	ip, err := splitLiteral(addr)
	if err != nil {
		return fmt.Errorf("listen.tailnet %w; use a Tailscale address (100.64.0.0/10) and port such as 100.64.0.9:7420", err)
	}
	if !ip.Is4() || !tailnetV4.Contains(ip) {
		return fmt.Errorf("listen.tailnet must be a Tailscale address (100.64.0.0/10), got %q", addr)
	}
	return nil
}

// splitLiteral parses ip:port (IPv6 in brackets) where the host is an IP
// literal and the port a number 0-65535.
func splitLiteral(addr string) (netip.Addr, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%q is not an IP address and port", addr)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("%q: %q is a host name, not an IP address", addr, host)
	}
	if ip.Is4() && strings.HasPrefix(addr, "[") {
		return netip.Addr{}, fmt.Errorf("%q: brackets are for IPv6 addresses only", addr)
	}
	if _, err := strconv.ParseUint(port, 10, 16); err != nil {
		return netip.Addr{}, fmt.Errorf("%q: port %q is not a number 0-65535", addr, port)
	}
	return ip, nil
}

func expandPath(p string) string {
	if p == "" {
		return p
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		p = home() + p[1:]
	}
	p = os.ExpandEnv(p)
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

// expandHome is expandPath without cleaning, so a ".." stays visible to
// the check that refuses it.
func expandHome(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		p = home() + p[1:]
	}
	return os.ExpandEnv(p)
}

// checkUnderHome: an absolute path strictly inside the home directory with
// no ".." segment and no control characters (on Windows, see also
// windowsSegments).
func checkUnderHome(p string) error {
	if strings.ContainsAny(p, "\x00\r\n") {
		return errors.New("must not contain control characters")
	}
	if !filepath.IsAbs(p) {
		return errors.New("must be an absolute path")
	}
	if runtime.GOOS == "windows" {
		if err := windowsSegments(p); err != nil {
			return err
		}
	}
	for _, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == filepath.Separator }) {
		if seg == ".." {
			return errors.New("must not contain ..")
		}
	}
	h := strings.TrimSuffix(filepath.Clean(home()), string(filepath.Separator)) + string(filepath.Separator)
	c := filepath.Clean(p)
	under := strings.HasPrefix(c, h)
	if runtime.GOOS == "windows" {
		under = len(c) >= len(h) && strings.EqualFold(c[:len(h)], h)
	}
	if !under || len(c) == len(h) {
		return errors.New("must be a directory inside the home directory")
	}
	return nil
}

// windowsSegments refuses path segments Windows would rewrite: a trailing
// dot or space (".. " is ".."), or a colon past the drive (a stream name).
func windowsSegments(p string) error {
	for i, seg := range strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }) {
		if i == 0 && len(seg) == 2 && seg[1] == ':' {
			continue
		}
		if strings.ContainsRune(seg, ':') || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ") {
			return errors.New("must not have a path segment ending in a dot or space, or containing a colon")
		}
	}
	return nil
}

func home() string {
	h, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return h
}
