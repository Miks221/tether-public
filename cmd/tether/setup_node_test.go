package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/daemon"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/relay"
	"github.com/Miks221/tether-public/internal/setup"
)

// setupHarness points every setup seam at temp files and fakes. Cursor,
// Kiro and DSH lookups never see this computer's installs, and the runner
// never execs launchctl or schtasks.
type setupHarness struct {
	home          string
	cfg           string
	runner        *setup.RecordingRunner
	node          *scriptNode
	cursor        cursorState
	cursorApplies int
	kiro          bridgeState
	dsh           bridgeState
	interactive   bool
	kiroInstalls  int
	dshInstalls   int
}

func (h *setupHarness) start(t *testing.T) {
	t.Helper()
	h.home = t.TempDir()
	t.Setenv("HOME", h.home)
	t.Setenv("USERPROFILE", h.home)
	t.Setenv("TETHER_CONFIG", "")
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	h.cfg = filepath.Join(h.home, "node.toml")
	if h.runner == nil {
		h.runner = &setup.RecordingRunner{PrintOut: "state = running\n"}
	}
	if h.node == nil {
		h.node = &scriptNode{}
	}

	prevRunner, prevTerm, prevExe := setupRunner, setupTerm, setupExe
	prevPlist, prevUID, prevGOOS := setupPlistPath, setupUID, setupGOOS
	prevNodeEvery, prevNodeLimit, prevRelayEvery := setupNodeEvery, setupNodeLimit, setupRelayEvery
	prevHost := setupHostName
	prevCursor, prevApply := setupCursorState, setupApplyCursor
	prevKiro, prevInstallKiro := setupKiroState, setupInstallKiro
	prevDSH, prevInstallDSH := setupDSHState, setupInstallDSH
	prevLocal, prevWithin := localNode, localNodeWithin

	setupRunner = h.runner
	setupGOOS = "darwin"
	setupTerm = func(io.Reader) bool { return h.interactive }
	setupExe = func() (string, error) { return "/usr/local/bin/tether", nil }
	setupNodeEvery = time.Millisecond
	setupNodeLimit = 2 * time.Second
	setupRelayEvery = time.Millisecond
	setupCursorState = func(string) (cursorState, error) {
		st := h.cursor
		if st == (cursorState{}) {
			st.Absent = true
		}
		return st, nil
	}
	setupApplyCursor = func(string, io.Writer, io.Writer) int {
		h.cursorApplies++
		return 0
	}
	setupKiroState = func(config.Node) (bridgeState, error) { return h.kiro, nil }
	setupInstallKiro = func(config.Node) error {
		h.kiroInstalls++
		return nil
	}
	setupDSHState = func(config.Node) (bridgeState, error) { return h.dsh, nil }
	setupInstallDSH = func(config.Node) error {
		h.dshInstalls++
		return nil
	}
	localNode = h.node.call
	localNodeWithin = func(cfg config.Node, action string, args any, _ time.Duration) (json.RawMessage, error) {
		return h.node.call(cfg, action, args)
	}
	t.Cleanup(func() {
		setupRunner, setupTerm, setupExe = prevRunner, prevTerm, prevExe
		setupPlistPath, setupUID, setupGOOS = prevPlist, prevUID, prevGOOS
		setupNodeEvery, setupNodeLimit, setupRelayEvery = prevNodeEvery, prevNodeLimit, prevRelayEvery
		setupHostName = prevHost
		setupCursorState, setupApplyCursor = prevCursor, prevApply
		setupKiroState, setupInstallKiro = prevKiro, prevInstallKiro
		setupDSHState, setupInstallDSH = prevDSH, prevInstallDSH
		localNode, localNodeWithin = prevLocal, prevWithin
	})
}

func (h *setupHarness) run(t *testing.T, args []string, stdin string) (int, string, string) {
	t.Helper()
	argv := append(append([]string{}, args...), "--config", h.cfg)
	var stdout, stderr bytes.Buffer
	code := cmdSetupNode(argv, strings.NewReader(stdin), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestSetupFreshComputer(t *testing.T) {
	h := &setupHarness{node: &scriptNode{connectOn: 3}}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	text := readFile(t, h.cfg)
	for _, want := range []string{`url = "wss://relay.example.com"`, "[push]", "enabled = true", "tether node configuration"} {
		if !strings.Contains(text, want) {
			t.Fatalf("node.toml missing %q\n%s", want, text)
		}
	}
	idPath := filepath.Join(h.home, ".config", "tether", "identity.json")
	id, err := identity.Load(idPath)
	if err != nil {
		t.Fatal(err)
	}
	line := relay.RosterLine(id.ID(), id.Public(), hostName())
	if !strings.Contains(stdout, line) || !strings.Contains(stdout, "sudo tether relay allow "+posixQuote(line)) {
		t.Fatalf("roster line missing\n%s", stdout)
	}
	for _, want := range []string{"relay: connected", "pairing code 12345678", "tether update auto on"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("missing %q\n%s\n%s", want, stdout, stderr)
		}
	}
	plist := filepath.Join(h.home, "Library", "LaunchAgents", "tether.daemon.plist")
	got := readFile(t, plist)
	state := filepath.Join(h.home, ".local", "state", "tether")
	want, err := daemon.LaunchdPlist("/usr/local/bin/tether", h.cfg, state)
	if err != nil {
		t.Fatal(err)
	}
	if got != want.Plist {
		t.Fatal("plist bytes differ from LaunchdPlist")
	}
	joined := strings.Join(h.runner.Cmds, "\n")
	uid := strconv.Itoa(os.Getuid())
	if !strings.Contains(joined, "launchctl bootout gui/"+uid+"/tether.daemon") || !strings.Contains(joined, "launchctl bootstrap gui/"+uid+" ") {
		t.Fatalf("service commands\n%s", joined)
	}
	if h.cursorApplies != 0 || h.kiroInstalls != 0 || h.dshInstalls != 0 {
		t.Fatalf("bridge installs cursor %d kiro %d dsh %d", h.cursorApplies, h.kiroInstalls, h.dshInstalls)
	}
	if h.node.saw("node.update.auto") {
		t.Fatal("setup called node.update.auto")
	}
	assertNoHooks(t, h.home)
}

func TestSetupRerunIsNoop(t *testing.T) {
	h := &setupHarness{
		node:   &scriptNode{},
		cursor: cursorState{Verified: true, App: "/nowhere/Cursor.app", Version: "0"},
	}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
	if code != 0 {
		t.Fatalf("first exit %d\n%s\n%s", code, stdout, stderr)
	}
	toml1 := readFile(t, h.cfg)
	vapid := filepath.Join(h.home, ".config", "tether", "vapid.json")
	key1 := readFile(t, vapid)
	plist := filepath.Join(h.home, "Library", "LaunchAgents", "tether.daemon.plist")
	plist1 := readFile(t, plist)
	mark := len(h.runner.Cmds)
	if h.cursorApplies != 0 {
		t.Fatalf("first run applied the cursor patch %d times", h.cursorApplies)
	}

	code, stdout, stderr = h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
	if code != 0 {
		t.Fatalf("second exit %d\n%s\n%s", code, stdout, stderr)
	}
	if readFile(t, h.cfg) != toml1 {
		t.Fatal("rerun rewrote node.toml")
	}
	if readFile(t, vapid) != key1 {
		t.Fatal("rerun rotated the push key")
	}
	if readFile(t, plist) != plist1 {
		t.Fatal("rerun rewrote the service definition")
	}
	for _, c := range h.runner.Cmds[mark:] {
		if strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") || strings.Contains(c, "kickstart") {
			t.Fatalf("rerun changed the service: %s", c)
		}
	}
	if h.cursorApplies != 0 {
		t.Fatal("rerun applied the cursor patch")
	}
	for _, want := range []string{"identity: ready", "relay: ready", "service: ready", "push: ready", "cursor patch: ready"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("missing %q\n%s", want, stdout)
		}
	}
	if !strings.Contains(stdout, "pairing code 12345678") {
		t.Fatalf("rerun did not offer pairing\n%s", stdout)
	}
}

func TestSetupNeedsRelayWhenNotInteractive(t *testing.T) {
	h := &setupHarness{}
	h.start(t)
	code, stdout, stderr := h.run(t, nil, "")
	if code != 2 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "--relay wss://") {
		t.Fatalf("stderr %q", stderr)
	}
	entries, err := os.ReadDir(h.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

func TestSetupRejectsBadRelayURL(t *testing.T) {
	h := &setupHarness{}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "https://relay.example.com:8443", "--yes"}, "")
	if code != 2 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "relay.url must be wss://") {
		t.Fatalf("stderr %q", stderr)
	}
	entries, err := os.ReadDir(h.home)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

func TestSetupSkippedStepsListed(t *testing.T) {
	h := &setupHarness{
		interactive: true,
		node:        &scriptNode{},
		cursor:      cursorState{App: "/nowhere/Cursor.app", Backup: "/nowhere/backup"},
	}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com"}, "n\nn\n")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "tether cursor patch apply") {
		t.Fatalf("missing later command\n%s", stdout)
	}
	if h.cursorApplies != 0 {
		t.Fatal("answering n still applied the cursor patch")
	}
}

func TestSetupPipedWithoutYesChangesNothing(t *testing.T) {
	h := &setupHarness{
		node:   &scriptNode{},
		cursor: cursorState{App: "/nowhere/Cursor.app", Backup: "/nowhere/backup"},
	}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(h.home, ".config", "tether", "identity.json")); err != nil {
		t.Fatal(err)
	}
	text := readFile(t, h.cfg)
	if !strings.Contains(text, `url = "wss://relay.example.com"`) || !strings.Contains(text, "enabled = true") {
		t.Fatalf("config not written\n%s", text)
	}
	if !strings.Contains(stdout, "pairing code 12345678") {
		t.Fatalf("pairing did not run\n%s", stdout)
	}
	for _, want := range []string{"tether daemon install", "tether cursor patch apply"} {
		if !strings.Contains(stdout, want) {
			t.Fatalf("missing %q\n%s", want, stdout)
		}
	}
	low := strings.ToLower(stdout + stderr)
	if strings.Contains(low, "kiro") || strings.Contains(low, "dsh") {
		t.Fatalf("absent apps were mentioned\n%s\n%s", stdout, stderr)
	}
	for _, c := range h.runner.Cmds {
		if strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") || strings.Contains(c, "kickstart") {
			t.Fatalf("piped setup ran %s", c)
		}
	}
	if h.cursorApplies != 0 || h.kiroInstalls != 0 || h.dshInstalls != 0 {
		t.Fatalf("confirm steps ran: cursor %d kiro %d dsh %d", h.cursorApplies, h.kiroInstalls, h.dshInstalls)
	}
	assertNoHooks(t, h.home)
}

func TestSetupWaitsForRelay(t *testing.T) {
	t.Run("poll", func(t *testing.T) {
		h := &setupHarness{node: &scriptNode{connectOn: 4}}
		h.start(t)
		start := time.Now()
		code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
		if code != 0 {
			t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("waited %s", time.Since(start))
		}
		if h.node.saw("relay.reconnect") {
			t.Fatal("poll called relay.reconnect")
		}
		if !strings.Contains(stdout, "sudo tether relay allow") || !strings.Contains(stdout, "relay: connected") {
			t.Fatalf("stdout\n%s", stdout)
		}
	})
	t.Run("enter", func(t *testing.T) {
		h := &setupHarness{
			interactive: true,
			node:        &scriptNode{connectOn: 30, flipOnReconnect: true},
		}
		h.start(t)
		start := time.Now()
		code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "\n")
		if code != 0 {
			t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
		}
		if time.Since(start) > 5*time.Second {
			t.Fatalf("enter took %s", time.Since(start))
		}
		if !h.node.saw("relay.reconnect") {
			t.Fatal("enter did not call relay.reconnect")
		}
		if !strings.Contains(stdout, "relay: connected") {
			t.Fatalf("stdout\n%s", stdout)
		}
	})
}

func TestSetupSkipsAbsentApps(t *testing.T) {
	h := &setupHarness{node: &scriptNode{}}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	low := strings.ToLower(stdout + stderr)
	if strings.Contains(low, "kiro") || strings.Contains(low, "dsh") {
		t.Fatalf("absent apps were mentioned\n%s\n%s", stdout, stderr)
	}
	if h.kiroInstalls != 0 || h.dshInstalls != 0 {
		t.Fatalf("installed kiro %d dsh %d", h.kiroInstalls, h.dshInstalls)
	}
}

func TestSetupLeavesAutoUpdateOff(t *testing.T) {
	h := &setupHarness{node: &scriptNode{}}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "tether update auto on") {
		t.Fatalf("missing hint\n%s", stdout)
	}
	if h.node.saw("node.update.auto") {
		t.Fatal("setup called node.update.auto")
	}
	update := filepath.Join(h.home, ".local", "state", "tether", "update.json")
	if _, err := os.Stat(update); !os.IsNotExist(err) {
		body, _ := os.ReadFile(update)
		t.Fatalf("update.json exists: %s", body)
	}
}

func TestSetupRestartsNodeWhenRelayChanges(t *testing.T) {
	h := &setupHarness{
		node:   &scriptNode{},
		cursor: cursorState{Verified: true, App: "/nowhere/Cursor.app", Version: "0"},
	}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("first exit %d\n%s\n%s", code, stdout, stderr)
	}
	mark := len(h.runner.Cmds)
	code, stdout, stderr = h.run(t, []string{"--relay", "wss://other.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("second exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(readFile(t, h.cfg), `url = "wss://other.example.com"`) {
		t.Fatalf("url not updated\n%s", readFile(t, h.cfg))
	}
	kick := false
	for _, c := range h.runner.Cmds[mark:] {
		if strings.Contains(c, "bootout") || strings.Contains(c, "bootstrap") {
			t.Fatalf("relay change reinstalled the service: %s", c)
		}
		if strings.Contains(c, "kickstart -k ") && strings.Contains(c, "/tether.daemon") {
			kick = true
		}
	}
	if !kick {
		t.Fatalf("no restart\n%s\n%s", strings.Join(h.runner.Cmds[mark:], "\n"), stdout)
	}
}

func TestSetupRestartsWindowsTaskWhenRelayChanges(t *testing.T) {
	h := &setupHarness{node: &scriptNode{}}
	h.start(t)
	setupGOOS = "windows"
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("first exit %d\n%s\n%s", code, stdout, stderr)
	}
	mark := len(h.runner.Cmds)
	code, stdout, stderr = h.run(t, []string{"--relay", "wss://other.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("second exit %d\n%s\n%s", code, stdout, stderr)
	}
	joined := strings.Join(h.runner.Cmds[mark:], "\n")
	if !strings.Contains(joined, "schtasks /End /TN tether daemon") || !strings.Contains(joined, "schtasks /Run /TN tether daemon") {
		t.Fatalf("windows restart\n%s\n%s\n%s", joined, stdout, stderr)
	}
}

func TestSetupTellsHandRunToRestart(t *testing.T) {
	h := &setupHarness{node: &scriptNode{}}
	h.start(t)
	setupGOOS = "freebsd"
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "Restart tether so it reloads the relay") {
		t.Fatalf("missing restart line\n%s\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "relay: ready") || strings.Contains(stdout, "relay: connected") {
		t.Fatalf("waited for the relay anyway\n%s", stdout)
	}
	for _, c := range h.runner.Cmds {
		if strings.Contains(c, "kickstart") || strings.Contains(c, "schtasks") {
			t.Fatalf("hand-run restart ran %s", c)
		}
	}
	if !strings.Contains(stdout, "restart tether, then tether setup") {
		t.Fatalf("missing later command\n%s", stdout)
	}
}

func TestSetupPrintsReconnectRefusal(t *testing.T) {
	h := &setupHarness{
		interactive: true,
		node: &scriptNode{
			connectOn:       100000,
			flipOnReconnect: true,
			reconnectFail:   true,
			reconnectReason: "no relay configured",
		},
	}
	h.start(t)
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes", "--no-pair"}, "\n")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, "no relay configured") {
		t.Fatalf("reason not printed\n%s\n%s", stdout, stderr)
	}
	if !h.node.saw("relay.reconnect") {
		t.Fatal("enter did not call relay.reconnect")
	}
}

func TestSetupQuotesHostname(t *testing.T) {
	h := &setupHarness{node: &scriptNode{connectOn: 100}}
	h.start(t)
	setupHostName = func() string { return "o'brien" }
	code, stdout, stderr := h.run(t, []string{"--relay", "wss://relay.example.com", "--yes", "--no-wait", "--no-pair"}, "")
	if code != 0 {
		t.Fatalf("exit %d\n%s\n%s", code, stdout, stderr)
	}
	if !strings.Contains(stdout, `o'\''brien'`) {
		t.Fatalf("hostname was not POSIX-quoted\n%s", stdout)
	}
}

type scriptNode struct {
	mu              sync.Mutex
	statusN         int
	connectOn       int
	connected       bool
	flipOnReconnect bool
	reconnectFail   bool
	reconnectReason string
	calls           []string
}

func (s *scriptNode) call(_ config.Node, action string, _ any) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, action)
	switch action {
	case "cursor.status":
		s.statusN++
		up := s.connected || s.connectOn == 0 || s.statusN >= s.connectOn
		return json.Marshal(map[string]any{
			"relay":  map[string]any{"connected": up, "last_error": ""},
			"update": map[string]any{"auto": false},
		})
	case "relay.reconnect":
		if s.flipOnReconnect {
			s.connected = true
		}
		if s.reconnectFail {
			reason := s.reconnectReason
			if reason == "" {
				reason = "refused"
			}
			return json.Marshal(map[string]any{"ok": false, "reason": reason})
		}
		return json.RawMessage(`{"ok":true}`), nil
	case "pair.issue":
		exp := time.Now().Add(time.Minute).UnixMilli()
		return json.Marshal(map[string]any{
			"code":            "12345678",
			"expires_at":      exp,
			"issued_at":       time.Now().UnixMilli(),
			"link":            "https://relay.example.com/#pair=test",
			"link_expires_at": exp,
			"fingerprint":     "ABCD",
		})
	case "pair.wait":
		return json.Marshal(map[string]any{
			"device":      "dev_test",
			"name":        "phone",
			"key_storage": "test",
			"entry":       "relay",
		})
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (s *scriptNode) saw(action string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if c == action {
			return true
		}
	}
	return false
}

func assertNoHooks(t *testing.T, home string) {
	t.Helper()
	err := filepath.WalkDir(home, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "hooks.json" {
			t.Fatalf("hooks.json created at %s", path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
