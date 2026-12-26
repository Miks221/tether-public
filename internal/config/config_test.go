package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sample = `
[listen]
tailnet = "100.100.1.2:7420"
tls_cert = "~/certs/node.crt"
tls_key = "~/certs/node.key"

[paths]
state = "~/state-dir"

[cursor]
executable = "~/cursor/Cursor.exe"
workspaces = ["~/work/a", "$TETHER_TEST_WS"]
debug_port = 9444
version = "3.23.12"

[[cursor.cards]]
class = "model-terms"
text = '(?i)terms of use'
buttons = ["Accept"]
accept = ["Accept"]
reject = ["Decline"]

[policy]
network_resume_limit = 5
auto_accept_model_terms = true

[fs_find]
roots = ["~/work"]

[workspace]
default = "~/Documents/main"

[[models]]
name = "deepseek"
base_url = "https://api.deepseek.com/v1"
key_file = "~/.config/keys/deepseek"
default = true
`

func TestLoadExpandsAndKeepsDefaults(t *testing.T) {
	t.Setenv("TETHER_TEST_WS", "/tmp/ws-b")
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte(sample), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := Load(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	home, _ := os.UserHomeDir()
	if n.Listen.Local != "127.0.0.1:7421" {
		t.Fatalf("default listen.local lost: %q", n.Listen.Local)
	}
	if n.Paths.State != filepath.Join(home, "state-dir") || !strings.HasPrefix(n.Cursor.Executable, home) {
		t.Fatalf("~ not expanded: %q %q", n.Paths.State, n.Cursor.Executable)
	}
	if n.LocalTokenPath() != filepath.Join(n.Paths.State, "local.token") || n.EventsDir() != filepath.Join(n.Paths.State, "events") {
		t.Fatalf("state paths must follow the state dir: %q %q", n.LocalTokenPath(), n.EventsDir())
	}
	if n.PluginsDir() != filepath.Join(n.Paths.Config, "plugins") || n.PluginsIndexPath() != filepath.Join(n.Paths.Config, "plugins.json") ||
		n.PluginStateDir("ab") != filepath.Join(n.Paths.State, "plugins", "ab") {
		t.Fatalf("plugin paths: %s %s %s", n.PluginsDir(), n.PluginsIndexPath(), n.PluginStateDir("ab"))
	}
	if !strings.HasPrefix(n.Listen.TLSCert, home) || !strings.HasPrefix(n.Listen.TLSKey, home) {
		t.Fatalf("tls paths not expanded: %q %q", n.Listen.TLSCert, n.Listen.TLSKey)
	}
	if n.Workspace.Default != filepath.Join(home, "Documents", "main") {
		t.Fatalf("workspace.default not expanded: %q", n.Workspace.Default)
	}
	if len(n.Cursor.Workspaces) != 2 || !strings.HasSuffix(filepath.ToSlash(n.Cursor.Workspaces[1]), "/tmp/ws-b") {
		t.Fatalf("env not expanded in workspaces: %v", n.Cursor.Workspaces)
	}
	if n.Policy.NetworkResumeLimit != 5 || !n.Policy.AutoAcceptModelTerms || n.FSFind.MaxResults != 200 || n.Cursor.DebugPort != 9444 {
		t.Fatalf("values not applied: %+v %+v", n.Policy, n.FSFind)
	}
	if len(n.Models) != 1 || !n.Models[0].Default || !strings.HasPrefix(n.Models[0].KeyFile, home) {
		t.Fatalf("models not parsed: %+v", n.Models)
	}
	if len(n.Cursor.Cards) != 1 {
		t.Fatalf("cards not parsed: %+v", n.Cursor.Cards)
	}
	if c := n.Cursor.Cards[0]; c.Class != "model-terms" || c.Text != "(?i)terms of use" || len(c.Buttons) != 1 || c.Accept[0] != "Accept" || c.Reject[0] != "Decline" || c.Both {
		t.Fatalf("card rule: %+v", c)
	}
}

func TestLoadMissingFileReturnsDefaults(t *testing.T) {
	n, err := Load(filepath.Join(t.TempDir(), "absent.toml"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("want ErrNotExist, got %v", err)
	}
	if n.Listen.Local != "127.0.0.1:7421" || n.Policy.NetworkResumeLimit != 3 || n.Policy.AutoResumeLimit != 30 || n.Policy.AutoResumeHourly != 60 {
		t.Fatalf("defaults missing: %+v", n)
	}
	if n.Cursor.DebugPort != 0 {
		t.Fatalf("Cursor's debug port must stay off unless configured, got %d", n.Cursor.DebugPort)
	}
	if !n.Antigravity.On() {
		t.Fatal("antigravity.enabled defaults to true")
	}
}

func TestAntigravityDefault(t *testing.T) {
	n := Default()
	if !n.Antigravity.On() {
		t.Fatal("enabled")
	}
	home, _ := os.UserHomeDir()
	if n.Antigravity.Dir() != filepath.Join(home, ".gemini", "antigravity") {
		t.Fatalf("dir %q", n.Antigravity.Dir())
	}
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte("[antigravity]\ndata_dir = \"/x\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Antigravity.On() {
		t.Fatal("data_dir alone must keep enabled")
	}
	if got.Antigravity.DataDir != "/x" {
		t.Fatalf("data_dir %q", got.Antigravity.DataDir)
	}
	off := filepath.Join(t.TempDir(), "off.toml")
	if err := os.WriteFile(off, []byte("[antigravity]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Load(off)
	if err != nil {
		t.Fatal(err)
	}
	if got.Antigravity.On() {
		t.Fatal("enabled = false must disable")
	}
}

func TestUpdateConfig(t *testing.T) {
	n := Default()
	if !n.Update.On() || n.Update.Every() != 6*time.Hour {
		t.Fatalf("defaults %+v", n.Update)
	}
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte("[update]\ncheck_interval = \"12h\"\nmirrors = [\"https://example.com/releases/\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil || !got.Update.On() || got.Update.Every() != 12*time.Hour || len(got.Update.Mirrors) != 1 {
		t.Fatalf("load %+v %v", got.Update, err)
	}
	off := filepath.Join(t.TempDir(), "off.toml")
	if err := os.WriteFile(off, []byte("[update]\nenabled = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err = Load(off)
	if err != nil || got.Update.On() {
		t.Fatalf("enabled = false: %+v %v", got.Update, err)
	}
	bad := Default()
	bad.Update.CheckInterval = "10s"
	if err := bad.Validate(); err == nil || !strings.Contains(err.Error(), "check_interval") {
		t.Fatal(err)
	}
	bad = Default()
	bad.Update.URL = "http://localhost/releases/"
	if err := bad.Validate(); err == nil {
		t.Fatal("localhost url accepted")
	}
	bad = Default()
	bad.Update.Mirrors = []string{"http://127.0.0.1:9/ok/"}
	if err := bad.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestValidateRefusesUnsafeListeners(t *testing.T) {
	cases := map[string]func(*Node){
		"public local":   func(n *Node) { n.Listen.Local = "0.0.0.0:7421" },
		"lan tailnet":    func(n *Node) { n.Listen.Tailnet = "192.168.1.5:7420" },
		"negative limit": func(n *Node) { n.Policy.NetworkResumeLimit = -1 },
		"no resume cap":  func(n *Node) { n.Policy.AutoResumeLimit = 0 },
		"no hourly cap":  func(n *Node) { n.Policy.AutoResumeHourly = 0 },
		"huge hourly":    func(n *Node) { n.Policy.AutoResumeHourly = 1001 },
		"http model":     func(n *Node) { n.Models = []Model{{Name: "x", BaseURL: "http://api.example.com", KeyFile: "k"}} },
		"two defaults": func(n *Node) {
			n.Models = []Model{{Name: "a", BaseURL: "https://a", KeyFile: "k", Default: true}, {Name: "b", BaseURL: "https://b", KeyFile: "k", Default: true}}
		},
		"model w/o key":   func(n *Node) { n.Models = []Model{{Name: "a", BaseURL: "https://a"}} },
		"debug port high": func(n *Node) { n.Cursor.DebugPort = 70000 },
		"public tailnet":  func(n *Node) { n.Listen.Tailnet = "0.0.0.0:7420" },
		"cert w/o key":    func(n *Node) { n.Listen.TLSCert = "/x/node.crt" },
		"key w/o cert":    func(n *Node) { n.Listen.TLSKey = "/x/node.key" },
	}
	for name, mutate := range cases {
		n := Default()
		mutate(&n)
		if err := n.Validate(); err == nil {
			t.Fatalf("%s: accepted", name)
		}
	}
	ok := Default()
	ok.Listen.Tailnet = "100.127.255.1:7420"
	ok.Models = []Model{{Name: "local", BaseURL: "http://127.0.0.1:11434/v1", KeyFile: "k"}}
	if err := ok.Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}
}

// Listen addresses are IP literals: net.Listen would resolve a host name,
// and the CLI and hooks send the loopback token to whatever it names.
func TestListenAddressesMustBeLiterals(t *testing.T) {
	for _, local := range []string{"127.0.0.1:7421", "127.0.0.1:0", "127.8.9.10:7421", "[::1]:7421", "[::1]:0"} {
		n := Default()
		n.Listen.Local = local
		if err := n.Validate(); err != nil {
			t.Fatalf("local %q rejected: %v", local, err)
		}
	}
	for _, local := range []string{
		"localhost:7421", "127.evil.example:7421", "127.0.0.1:7421@evil.example", "127.0.0.1:7421/x", "127.0.0.1",
		"127.0.0.1:", "127.0.0.1:http", "127.0.0.1:70000", "[127.0.0.1]:7421", "[::ffff:127.0.0.1]:7421", "[::1%lo]:7421",
		"::1:7421", "10.0.0.1:7421", " 127.0.0.1:7421",
	} {
		n := Default()
		n.Listen.Local = local
		if err := n.Validate(); err == nil || !strings.Contains(err.Error(), "listen.local") {
			t.Fatalf("local %q accepted: %v", local, err)
		}
	}
	for _, tailnet := range []string{"100.64.0.0:7420", "100.100.1.2:7420", "100.127.255.255:443"} {
		n := Default()
		n.Listen.Tailnet = tailnet
		if err := n.Validate(); err != nil {
			t.Fatalf("tailnet %q rejected: %v", tailnet, err)
		}
	}
	for _, tailnet := range []string{
		"100.64.x.example:7420", "100.64abc.0.1:7420", "100.64.0.1.example:7420", "node.tail1234.ts.net:7420", "100.63.255.255:7420",
		"100.128.0.1:7420", "100.64.0.9", "100.64.0.9:ssh", "[::ffff:100.64.0.9]:7420", "[fd7a:115c:a1e0::1]:7420", "[100.64.0.9]:7420",
	} {
		n := Default()
		n.Listen.Tailnet = tailnet
		err := n.Validate()
		if err == nil || !strings.Contains(err.Error(), "100.64.0.0/10") {
			t.Fatalf("tailnet %q: %v", tailnet, err)
		}
	}
	n := Default()
	n.Listen.Local = "localhost:7421"
	if err := n.Validate(); err == nil || !strings.Contains(err.Error(), "host name") || !strings.Contains(err.Error(), "127.0.0.1:7421") {
		t.Fatalf("a host name needs a clear message: %v", err)
	}
}

func TestPublicTailnetErrorNamesTheAllowedRange(t *testing.T) {
	n := Default()
	n.Listen.Tailnet = "0.0.0.0:7420"
	err := n.Validate()
	if err == nil || !strings.Contains(err.Error(), "100.64.0.0/10") {
		t.Fatalf("error must say only tailnet addresses are allowed, got %v", err)
	}
}

func TestResolvePathPrefersFlagThenEnv(t *testing.T) {
	t.Setenv("TETHER_CONFIG", "")
	if got := ResolvePath(""); got != DefaultPath() {
		t.Fatalf("no flag, no env: %q", got)
	}
	env := filepath.Join(t.TempDir(), "env.toml")
	t.Setenv("TETHER_CONFIG", env)
	if got := ResolvePath(""); got != env {
		t.Fatalf("env ignored: %q", got)
	}
	flag := filepath.Join(t.TempDir(), "flag.toml")
	if got := ResolvePath(flag); got != flag {
		t.Fatalf("flag must win: %q", got)
	}
}

func TestModelTermsGraceConfiguration(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  time.Duration
		valid bool
	}{
		{"", 3 * time.Second, true}, {`"125ms"`, 125 * time.Millisecond, true}, {`"0s"`, 0, true}, {`"-1s"`, 0, false}, {`"61s"`, 0, false}, {`"tomorrow"`, 0, false},
	} {
		file := filepath.Join(t.TempDir(), "node.toml")
		body := "[policy]\n"
		if tc.value != "" {
			body += "model_terms_grace = " + tc.value + "\n"
		}
		if err := os.WriteFile(file, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(file)
		if (err == nil) != tc.valid {
			t.Fatalf("%s: %v", tc.value, err)
		}
		if tc.valid && time.Duration(cfg.Policy.ModelTermsGrace) != tc.want {
			t.Fatalf("%s: %v", tc.value, cfg.Policy.ModelTermsGrace)
		}
	}
}

func TestDSHConfig(t *testing.T) {
	file := filepath.Join(t.TempDir(), "node.toml")
	body := "[dsh]\nhome = \"~/dsh-home\"\nprofile = \"desktop\"\nexecutable = \"~/DSH.exe\"\n"
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(file)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DSH.Home != filepath.Join(home(), "dsh-home") || cfg.DSH.Profile != "desktop" || cfg.DSH.Executable != filepath.Join(home(), "DSH.exe") {
		t.Fatalf("expanded %+v", cfg.DSH)
	}
	if cfg.DSHBridgeKeyPath() != filepath.Join(cfg.Paths.Config, "dsh-bridge.key") {
		t.Fatalf("key path %s", cfg.DSHBridgeKeyPath())
	}
	cfg.DSH.Profile = `../desk`
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "dsh.profile") {
		t.Fatalf("bad profile: %v", err)
	}
}

func loadCursor(t *testing.T, body string) (Node, error) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(file)
}

func TestCursorMoltenDefault(t *testing.T) {
	if !Default().Cursor.MoltenEnabled() || !(Cursor{}).MoltenEnabled() {
		t.Fatal("molten must default to on")
	}
	cfg, err := loadCursor(t, "[cursor]\nwatch = false\n")
	if err != nil || !cfg.Cursor.MoltenEnabled() || cfg.Cursor.MoltenDaemonDir != "" {
		t.Fatalf("unset: %v %+v", err, cfg.Cursor)
	}
	cfg, err = loadCursor(t, "[cursor]\nmolten = false\n")
	if err != nil || cfg.Cursor.MoltenEnabled() {
		t.Fatalf("molten = false: %v %v", err, cfg.Cursor.MoltenEnabled())
	}
	cfg, err = loadCursor(t, "[cursor]\nmolten = true\nmolten_daemon_dir = \"~/.daemon-test\"\n")
	if err != nil || !cfg.Cursor.MoltenEnabled() || cfg.Cursor.MoltenDaemonDir != filepath.Join(home(), ".daemon-test") {
		t.Fatalf("override: %v %q", err, cfg.Cursor.MoltenDaemonDir)
	}
}

func TestCursorMoltenDaemonDirRejects(t *testing.T) {
	h := home()
	for _, dir := range []string{
		"relative/daemon",
		"~/.daemon/../elsewhere",
		"~/.daemon/..",
		h + "/.daemon/../.daemon",
		"~",
		h,
		filepath.Dir(h),
		filepath.Join(filepath.Dir(h), filepath.Base(h)+"x", ".daemon"),
		"~/.daemon\nx",
	} {
		body := "[cursor]\nmolten_daemon_dir = " + strconvQuote(dir) + "\n"
		if _, err := loadCursor(t, body); err == nil || !strings.Contains(err.Error(), "cursor.molten_daemon_dir") {
			t.Errorf("%q: %v", dir, err)
		}
	}
	// the dot-dot never disappears through path cleaning before the check
	n := Default()
	n.Cursor.MoltenDaemonDir = h + string(filepath.Separator) + ".daemon" + string(filepath.Separator) + ".." + string(filepath.Separator) + ".x"
	if err := n.Validate(); err == nil {
		t.Fatal("Validate accepted a path with ..")
	}
}

func TestWindowsDaemonDirSegments(t *testing.T) {
	for _, p := range []string{
		`C:\Users\Bob\.daemon-x\.. `,
		`C:\Users\Bob\.daemon-x\. `,
		`C:\Users\Bob\.daemon-x\...`,
		`C:\Users\Bob\.daemon.`,
		`C:\Users\Bob\.daemon `,
		`C:\Users\Bob\.daemon:ads`,
		`C:\Users\Bob\a:b\.daemon`,
		`C:\Users\Bob\.\.daemon`,
		`C:/Users/Bob/.daemon./x`,
	} {
		if err := windowsSegments(p); err == nil {
			t.Errorf("accepted %q", p)
		}
	}
	for _, p := range []string{`C:\Users\Bob\.daemon-x`, `c:/users/bob/.daemon/backends/abc`, `\\server\share\Bob\.daemon`} {
		if err := windowsSegments(p); err != nil {
			t.Errorf("%q: %v", p, err)
		}
	}
}

func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestSuggestConfigValidation(t *testing.T) {
	key := filepath.Join(t.TempDir(), "k")
	if err := os.WriteFile(key, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ok := Default()
	ok.Models = []Model{{Name: "ds", BaseURL: "https://api.example.com/v1", KeyFile: key, Default: true}}
	ok.Suggest = Suggest{Enable: true, ModelID: "m"}
	if err := ok.Validate(); err != nil {
		t.Fatal(err)
	}
	bad := []struct {
		name string
		mut  func(*Node)
	}{
		{"enable without models", func(n *Node) { n.Models = nil; n.Suggest = Suggest{Enable: true, ModelID: "m"} }},
		{"enable without model_id", func(n *Node) {
			n.Models = []Model{{Name: "ds", BaseURL: "https://a", KeyFile: key}}
			n.Suggest = Suggest{Enable: true}
		}},
		{"loopback host trick", func(n *Node) {
			n.Models = []Model{{Name: "ds", BaseURL: "http://localhost.example/v1", KeyFile: key}}
		}},
		{"userinfo", func(n *Node) {
			n.Models = []Model{{Name: "ds", BaseURL: "http://127.0.0.1@evil.com/v1", KeyFile: key}}
		}},
		{"bad suggest host", func(n *Node) {
			n.Models = []Model{{Name: "ds", BaseURL: "https://a", KeyFile: key, Default: true}}
			n.Suggest = Suggest{Enable: true, ModelID: "m", Hosts: []string{"cursor", "nope"}}
		}},
	}
	for _, c := range bad {
		n := Default()
		c.mut(&n)
		if err := n.Validate(); err == nil {
			t.Fatalf("%s accepted", c.name)
		}
	}
}

func TestConfigOriginAllow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.toml")
	body := "[origin]\nmcp_allow = [\"docs/search\", \" github.com/get_issue \", \"docs\", \"/x\", \"a/b/c\", \"svc/*\", \"$(x)/y\"]\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	keep, ignored := n.Origin.Allowed()
	if strings.Join(keep, ",") != "docs/search,github.com/get_issue" {
		t.Fatalf("kept %q", keep)
	}
	if len(ignored) != 5 {
		t.Fatalf("ignored %q", ignored)
	}
	if keep, _ := Default().Origin.Allowed(); len(keep) != 0 {
		t.Fatalf("default allows %q", keep)
	}
}
