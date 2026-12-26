package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/daemon"
	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/relay"
	"github.com/Miks221/tether-public/internal/setup"
	"github.com/Miks221/tether-public/internal/webpush"
)

// Seams so `tether setup` tests never call launchctl, schtasks, or a real
// Cursor, Kiro, or DSH install, and never dial the local node.
var (
	setupRunner     setup.Runner = setup.ExecRunner{}
	setupTerm                    = setup.IsTerminal
	setupExe                     = setup.CurrentExe
	setupPlistPath               = daemon.LaunchdPath
	setupUID                     = func() string { return strconv.Itoa(os.Getuid()) }
	setupGOOS                    = runtime.GOOS
	setupHostName                = hostName
	setupNodeEvery               = 500 * time.Millisecond
	setupNodeLimit               = 30 * time.Second
	setupRelayEvery              = 2 * time.Second

	setupCursorState = inspectCursor
	setupApplyCursor = applyCursorPatch
	setupKiroState   = inspectKiro
	setupInstallKiro = installKiroForSetup
	setupDSHState    = inspectDSH
	setupInstallDSH  = installDSHForSetup
)

// cursorState is what the Cursor step needs to decide. Tests fill it in
// directly so resolveCursor never looks at /Applications.
type cursorState struct {
	Absent    bool
	NoAdapter bool
	Verified  bool
	Version   string
	App       string
	Backup    string
	Supported string
}

// bridgeState is a Kiro or DSH install: Present means the app is there,
// Ready means tether's bridge is already current.
type bridgeState struct {
	Present bool
	Ready   bool
	Where   string
}

type laterStep struct {
	what string
	cmd  string
}

type serviceOutcome struct {
	started     bool
	skipped     bool
	unsupported bool
	ready       bool
	code        int
}

func cmdSetupNode(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	relayFlag := fs.String("relay", "", "relay URL (wss://host)")
	relaySSH := fs.String("relay-ssh", "", "register this computer using an existing SSH login to your relay server")
	yes := fs.Bool("yes", false, "confirm every step")
	noWait := fs.Bool("no-wait", false, "do not wait for the relay to accept this node")
	noPair := fs.Bool("no-pair", false, "do not start pairing")
	cfgFlag := fs.String("config", "", "path of node.toml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if len(fs.Args()) > 0 {
		fmt.Fprintf(stderr, "tether setup: unexpected argument %q\n", fs.Args()[0])
		return 2
	}
	if setupGOOS == "linux" && setupUID() == "0" {
		fmt.Fprintln(stderr, "tether setup: run as the user who uses the AI apps, without sudo; for a server use tether setup relay")
		return 2
	}
	if *relaySSH != "" && !setupSSHHost.MatchString(*relaySSH) {
		fmt.Fprintln(stderr, "tether setup: --relay-ssh must be an SSH hostname or user@host")
		return 2
	}
	p := &setup.Prompter{In: stdin, Out: stdout, Yes: *yes, Term: setupTerm}

	chosen, code := chooseRelay(*relayFlag, *cfgFlag, p, stdout, stderr)
	if code != 0 {
		return code
	}
	pre, _, missing, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether setup: %v\n", err)
		return 1
	}
	existing := ""
	if !missing {
		existing = strings.TrimSpace(pre.Relay.URL)
	}
	kept := false
	if existing != "" && existing != chosen {
		if !*yes && !p.Terminal() {
			fmt.Fprintf(stderr, "tether setup: node.toml relay url is %s; rerun with --yes to replace it with %s\n", existing, chosen)
			return 2
		}
		if !*yes {
			ok, cerr := p.Confirm(fmt.Sprintf("relay: node.toml has %s; replace it with %s", existing, chosen))
			if cerr != nil {
				return failStep(stderr, "relay", cerr)
			}
			if !ok {
				chosen = existing
				kept = true
			}
		}
	}

	cfg, path, code := stepIdentity(*cfgFlag, stdout, stderr)
	if code != 0 {
		return code
	}
	cfg, relayChanged, code := stepRelayConfig(path, chosen, relayDisplayName(), kept, stdout, stderr)
	if code != 0 {
		return code
	}

	var later []laterStep
	finish := func(code int) int {
		if len(later) > 0 {
			fmt.Fprintln(stdout, "still to do:")
			for _, step := range later {
				fmt.Fprintf(stdout, "  %s\n    %s\n", step.what, step.cmd)
			}
		}
		if code == 0 {
			fmt.Fprintln(stdout, "automatic updates stay off. Turn them on with: tether update auto on")
		}
		return code
	}

	outcome := runServiceInstall("tether setup", "fix this and run tether setup again", p, cfg, path, stdout, stderr)
	if outcome.code != 0 {
		listNeedsNode(cfg, *cfgFlag, &later)
		return finish(outcome.code)
	}
	if outcome.unsupported {
		later = append(later, laterStep{"startup service", "tether daemon"})
	} else if outcome.skipped {
		later = append(later, laterStep{"startup service", withConfig("tether daemon install --yes", *cfgFlag)})
	}

	nodeUp := true
	if !outcome.started {
		if err := pingNode(cfg); err != nil {
			nodeUp = false
			fmt.Fprintln(stdout, "node: not reachable; skipping steps that need it")
		}
	}
	if !nodeUp {
		listNeedsNode(cfg, *cfgFlag, &later)
		if code := stepPush(cfg, stdout, stderr); code != 0 {
			return finish(code)
		}
		return finish(0)
	}
	skipRelay := false
	if relayChanged && !outcome.started {
		if outcome.ready {
			if err := restartLoadedNode(); err != nil {
				return finish(failStep(stderr, "relay", err))
			}
			fmt.Fprintln(stdout, "relay: restarted the node so it reloads the relay")
			if err := setup.WaitForNode(context.Background(), setupNodeEvery, setupNodeLimit, func() error {
				return pingNode(cfg)
			}); err != nil {
				fmt.Fprintf(stderr, "see %s and ~/Library/Logs\n", cfg.DaemonLogPath())
				return finish(failStep(stderr, "relay", err))
			}
		} else {
			fmt.Fprintln(stdout, "relay: node.toml changed. Restart tether so it reloads the relay, then run tether setup again.")
			later = append(later, laterStep{"restart tether", "restart tether, then " + withConfig("tether setup", *cfgFlag)})
			skipRelay = true
		}
	}
	if !skipRelay {
		if *relaySSH != "" {
			state, stateErr := nodeRelay(cfg)
			if stateErr == nil && !state.Matches(cfg.Relay.URL) {
				line, lineErr := rosterLine(cfg)
				if lineErr != nil {
					return finish(failStep(stderr, "relay", lineErr))
				}
				fmt.Fprintf(stdout, "on the relay server run: sudo tether relay allow %s\n", posixQuote(line))
				approved, approveErr := p.Confirm("relay: add this computer's public identity to " + *relaySSH + " using your existing SSH and sudo access")
				if approveErr != nil {
					return finish(failStep(stderr, "relay", approveErr))
				}
				if approved {
					if err := setupRelaySSH(*relaySSH, line); err != nil {
						return finish(failStep(stderr, "relay", err))
					}
				}
			}
		}
		if code := stepRelayWait(p, cfg, *cfgFlag, *noWait, stdout, stderr, &later); code != 0 {
			return finish(code)
		}
	}
	if code := stepCursor(p, *cfgFlag, stdout, stderr, &later); code != 0 {
		return finish(code)
	}
	if code := stepKiro(p, cfg, *cfgFlag, stdout, stderr, &later); code != 0 {
		return finish(code)
	}
	if code := stepDSH(p, cfg, *cfgFlag, stdout, stderr, &later); code != 0 {
		return finish(code)
	}
	if code := stepPush(cfg, stdout, stderr); code != 0 {
		return finish(code)
	}
	if code := stepPair(*noPair, *cfgFlag, stdin, stdout, stderr, &later); code != 0 {
		return finish(code)
	}
	return finish(0)
}

// installDaemonService is `tether daemon install` without --print.
// A non-terminal stdin without --yes returns before any service command.
func installDaemonService(yes bool, cfgFlag string, stdout, stderr io.Writer) int {
	if !yes && !setup.IsTerminal(os.Stdin) {
		fmt.Fprintln(stderr, "tether daemon install: stdin is not a terminal; pass --yes to install")
		return 2
	}
	cfg, path, missing, err := loadConfig(cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether daemon install: %v\n", err)
		return 1
	}
	if missing {
		fmt.Fprintln(stderr, "tether daemon install: no node.toml (run tether init or tether setup first)")
		return 1
	}
	p := &setup.Prompter{In: os.Stdin, Out: stdout, Yes: yes, Term: setup.IsTerminal}
	return runServiceInstall("tether daemon install", "fix this and run tether daemon install again", p, cfg, path, stdout, stderr).code
}

func chooseRelay(flagURL, cfgFlag string, p *setup.Prompter, stdout, stderr io.Writer) (string, int) {
	flagURL = normalizeSetupRelay(flagURL)
	if flagURL != "" {
		if err := (config.NodeRelay{URL: flagURL}).Check(); err != nil {
			fmt.Fprintf(stderr, "tether setup: %v\n", err)
			return "", 2
		}
		return flagURL, 0
	}
	cfg, _, missing, err := loadConfig(cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether setup: %v\n", err)
		return "", 1
	}
	if !missing {
		if u := strings.TrimSpace(cfg.Relay.URL); u != "" {
			return u, 0
		}
	}
	if !p.Terminal() {
		fmt.Fprintf(stderr, "tether setup: no relay URL. Run tether setup --relay wss://<your relay>\n")
		return "", 2
	}
	p.DiscardAhead()
	fmt.Fprint(stdout, "relay URL (wss://host): ")
	line, ok := p.Next(context.Background())
	if !ok || strings.TrimSpace(line) == "" {
		fmt.Fprintf(stderr, "tether setup: no relay URL. Run tether setup --relay wss://<your relay>\n")
		return "", 2
	}
	u := normalizeSetupRelay(line)
	if err := (config.NodeRelay{URL: u}).Check(); err != nil {
		fmt.Fprintf(stderr, "tether setup: %v\n", err)
		return "", 2
	}
	return u, 0
}

func stepIdentity(cfgFlag string, stdout, stderr io.Writer) (config.Node, string, int) {
	cfg, path, missing, err := loadConfig(cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether setup: identity: %v\n", err)
		fmt.Fprintln(stderr, "fix this and run tether setup again")
		return config.Node{}, "", 1
	}
	if _, statErr := os.Stat(cfg.IdentityPath()); !missing && statErr == nil {
		fmt.Fprintln(stdout, "identity: ready")
		return cfg, path, 0
	}
	args := []string{}
	if cfgFlag != "" {
		args = []string{"--config", cfgFlag}
	}
	if cmdInit(args, stdout, stderr) != 0 {
		fmt.Fprintln(stderr, "fix this and run tether setup again")
		return config.Node{}, "", 1
	}
	cfg, path, _, err = loadConfig(cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether setup: identity: %v\n", err)
		fmt.Fprintln(stderr, "fix this and run tether setup again")
		return config.Node{}, "", 1
	}
	return cfg, path, 0
}

func stepRelayConfig(path, chosen, name string, kept bool, stdout, stderr io.Writer) (config.Node, bool, int) {
	cfg, err := config.Load(path)
	if err != nil {
		return config.Node{}, false, failStep(stderr, "relay", err)
	}
	current := strings.TrimSpace(cfg.Relay.URL)
	changed := false
	switch {
	case current == "":
		wrote, err := setup.SetRelayURL(path, chosen, name, true)
		if err != nil {
			return config.Node{}, false, failStep(stderr, "relay", err)
		}
		changed = wrote
		fmt.Fprintf(stdout, "relay: set %s\n", chosen)
	case current == chosen && kept:
		fmt.Fprintf(stdout, "relay: kept %s\n", current)
	case current == chosen:
		fmt.Fprintln(stdout, "relay: ready")
	default:
		wrote, err := setup.SetRelayURL(path, chosen, "", true)
		if err != nil {
			return config.Node{}, false, failStep(stderr, "relay", err)
		}
		changed = wrote
		fmt.Fprintf(stdout, "relay: set %s\n", chosen)
	}
	push, err := setup.EnsurePushEnabled(path)
	if err != nil {
		return config.Node{}, false, failStep(stderr, "push", err)
	}
	if push {
		changed = true
		fmt.Fprintln(stdout, "push: enabled in node.toml")
	}
	cfg, err = config.Load(path)
	if err != nil {
		return config.Node{}, false, failStep(stderr, "relay", err)
	}
	return cfg, changed, 0
}

func runServiceInstall(prefix, rerun string, p *setup.Prompter, cfg config.Node, cfgPath string, stdout, stderr io.Writer) serviceOutcome {
	svc, err := serviceFor(cfg, cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "%s: service: %v\n%s\n", prefix, err, rerun)
		return serviceOutcome{code: 1}
	}
	plan, err := svc.Plan()
	if err != nil {
		fmt.Fprintf(stderr, "%s: service: %v\n%s\n", prefix, err, rerun)
		return serviceOutcome{code: 1}
	}
	if plan.Unsupported {
		fmt.Fprintln(stdout, plan.Summary)
		return serviceOutcome{unsupported: true}
	}
	if plan.Ready {
		fmt.Fprintln(stdout, "service: ready")
		return serviceOutcome{ready: true}
	}
	ok, err := p.Confirm(plan.Summary)
	if err != nil {
		fmt.Fprintf(stderr, "%s: service: %v\n%s\n", prefix, err, rerun)
		return serviceOutcome{code: 1}
	}
	if !ok {
		fmt.Fprintln(stdout, "service: skipped")
		return serviceOutcome{skipped: true}
	}
	if err := svc.Apply(); err != nil {
		fmt.Fprintf(stderr, "%s: service: %v\n%s\n", prefix, err, rerun)
		return serviceOutcome{code: 1}
	}
	fmt.Fprintln(stdout, "service: installed")
	if err := setup.WaitForNode(context.Background(), setupNodeEvery, setupNodeLimit, func() error {
		return pingNode(cfg)
	}); err != nil {
		fmt.Fprintf(stderr, "%s: service: %v\n", prefix, err)
		fmt.Fprintf(stderr, "see %s and ~/Library/Logs\n%s\n", cfg.DaemonLogPath(), rerun)
		return serviceOutcome{started: true, code: 1}
	}
	fmt.Fprintln(stdout, "service: node is up")
	return serviceOutcome{started: true}
}

func serviceFor(cfg config.Node, cfgPath string) (setup.Service, error) {
	exe, err := setupExe()
	if err != nil {
		return setup.Service{}, err
	}
	plist, err := setupPlistPath()
	if err != nil {
		return setup.Service{}, err
	}
	return setup.Service{
		GOOS:       setupGOOS,
		UID:        setupUID(),
		Exe:        exe,
		ConfigPath: cfgPath,
		StateDir:   cfg.Paths.State,
		PlistPath:  plist,
		Runner:     setupRunner,
	}, nil
}

func stepRelayWait(p *setup.Prompter, cfg config.Node, cfgFlag string, noWait bool, stdout, stderr io.Writer, later *[]laterStep) int {
	st, err := nodeRelay(cfg)
	if err != nil {
		return failStep(stderr, "relay", err)
	}
	if st.Matches(cfg.Relay.URL) {
		fmt.Fprintln(stdout, "relay: ready")
		return 0
	}
	line, err := rosterLine(cfg)
	if err != nil {
		return failStep(stderr, "relay", err)
	}
	fmt.Fprintln(stdout, line)
	fmt.Fprintf(stdout, "on the relay server run: sudo tether relay allow %s\n", posixQuote(line))
	if noWait {
		fmt.Fprintln(stdout, "relay: not waiting (--no-wait). Run tether setup again to wait for the relay.")
		*later = append(*later, laterStep{"wait for the relay", withConfig("tether setup", cfgFlag)})
		return 0
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	err = (setup.RelayWait{
		Every: setupRelayEvery,
		Status: func() (setup.RelayState, error) {
			return nodeRelay(cfg)
		},
		WantURL: cfg.Relay.URL,
		Reconnect: func() error {
			raw, err := localNode(cfg, "relay.reconnect", map[string]any{})
			if err != nil {
				return err
			}
			var resp struct {
				OK     *bool  `json:"ok"`
				Reason string `json:"reason"`
			}
			if json.Unmarshal(raw, &resp) != nil || resp.OK == nil || *resp.OK {
				return nil
			}
			if resp.Reason == "" {
				resp.Reason = "reconnect refused"
			}
			return errors.New(resp.Reason)
		},
		OnError: func(msg string) {
			fmt.Fprintf(stdout, "relay: %s\n", msg)
		},
	}).Until(ctx, p.Lines())
	if errors.Is(err, context.Canceled) {
		fmt.Fprintln(stdout, "relay: stopped waiting. Run tether setup again to continue.")
		*later = append(*later, laterStep{"wait for the relay", withConfig("tether setup", cfgFlag)})
		return 0
	}
	if err != nil {
		return failStep(stderr, "relay", err)
	}
	fmt.Fprintln(stdout, "relay: connected")
	return 0
}

func stepCursor(p *setup.Prompter, cfgFlag string, stdout, stderr io.Writer, later *[]laterStep) int {
	st, err := setupCursorState(cfgFlag)
	if err != nil {
		return failStep(stderr, "cursor patch", err)
	}
	switch {
	case st.Absent:
		fmt.Fprintln(stdout, "cursor patch: no Cursor install found; skipping")
		return 0
	case st.NoAdapter:
		fmt.Fprintf(stdout, "cursor patch: Cursor %s has no adapter (supported: %s); skipping\n", st.Version, st.Supported)
		return 0
	case st.Verified:
		fmt.Fprintln(stdout, "cursor patch: ready")
		return 0
	}
	ok, err := p.Confirm(fmt.Sprintf("cursor patch: change a few files in %s; originals are backed up under %s; tether cursor patch revert restores them byte for byte; reload the Cursor window afterwards", st.App, st.Backup))
	if err != nil {
		return failStep(stderr, "cursor patch", err)
	}
	if !ok {
		fmt.Fprintln(stdout, "cursor patch: skipped")
		*later = append(*later, laterStep{"Cursor bridge", withConfig("tether cursor patch apply", cfgFlag)})
		return 0
	}
	if code := setupApplyCursor(cfgFlag, stdout, stderr); code != 0 {
		fmt.Fprintln(stderr, "fix this and run tether setup again")
		return code
	}
	fmt.Fprintln(stdout, "cursor patch: applied")
	return 0
}

func stepKiro(p *setup.Prompter, cfg config.Node, cfgFlag string, stdout, stderr io.Writer, later *[]laterStep) int {
	st, err := setupKiroState(cfg)
	if err != nil {
		return failStep(stderr, "kiro bridge", err)
	}
	if !st.Present {
		return 0
	}
	if st.Ready {
		fmt.Fprintln(stdout, "kiro bridge: ready")
		return 0
	}
	ok, err := p.Confirm(fmt.Sprintf("kiro bridge: install tether's bridge with Kiro's command line (%s); reload Kiro afterwards", st.Where))
	if err != nil {
		return failStep(stderr, "kiro bridge", err)
	}
	if !ok {
		fmt.Fprintln(stdout, "kiro bridge: skipped")
		*later = append(*later, laterStep{"Kiro bridge", withConfig("tether kiro bridge install", cfgFlag)})
		return 0
	}
	if err := setupInstallKiro(cfg); err != nil {
		return failStep(stderr, "kiro bridge", err)
	}
	fmt.Fprintln(stdout, "kiro bridge: installed")
	return 0
}

func stepDSH(p *setup.Prompter, cfg config.Node, cfgFlag string, stdout, stderr io.Writer, later *[]laterStep) int {
	st, err := setupDSHState(cfg)
	if err != nil {
		return failStep(stderr, "dsh bridge", err)
	}
	if !st.Present {
		return 0
	}
	if st.Ready {
		fmt.Fprintln(stdout, "dsh bridge: ready")
		return 0
	}
	ok, err := p.Confirm(fmt.Sprintf("dsh bridge: write tether's bridge into %s; this does not modify DSH's own install; restart DSH afterwards", st.Where))
	if err != nil {
		return failStep(stderr, "dsh bridge", err)
	}
	if !ok {
		fmt.Fprintln(stdout, "dsh bridge: skipped")
		*later = append(*later, laterStep{"DSH bridge", withConfig("tether dsh bridge install", cfgFlag)})
		return 0
	}
	if err := setupInstallDSH(cfg); err != nil {
		return failStep(stderr, "dsh bridge", err)
	}
	fmt.Fprintln(stdout, "dsh bridge: installed")
	return 0
}

func stepPush(cfg config.Node, stdout, stderr io.Writer) int {
	_, created, err := webpush.Init(cfg.VAPIDPath())
	if err != nil {
		return failStep(stderr, "push", err)
	}
	if created {
		fmt.Fprintf(stdout, "push: created %s\n", cfg.VAPIDPath())
	} else {
		fmt.Fprintln(stdout, "push: ready")
	}
	return 0
}

func stepPair(noPair bool, cfgFlag string, stdin io.Reader, stdout, stderr io.Writer, later *[]laterStep) int {
	if noPair {
		fmt.Fprintln(stdout, "pair: skipped (--no-pair)")
		*later = append(*later, laterStep{"pairing", withConfig("tether pair", cfgFlag)})
		return 0
	}
	args := []string{}
	if cfgFlag != "" {
		args = []string{"--config", cfgFlag}
	}
	if cmdPair(args, stdin, stdout, stderr) != 0 {
		fmt.Fprintln(stderr, "fix this and run tether setup again")
		return 1
	}
	return 0
}

func listNeedsNode(cfg config.Node, cfgFlag string, later *[]laterStep) {
	*later = append(*later, laterStep{"wait for the relay", withConfig("tether setup", cfgFlag)})
	*later = append(*later, laterStep{"Cursor bridge", withConfig("tether cursor patch apply", cfgFlag)})
	if st, err := setupKiroState(cfg); err == nil && st.Present && !st.Ready {
		*later = append(*later, laterStep{"Kiro bridge", withConfig("tether kiro bridge install", cfgFlag)})
	}
	if st, err := setupDSHState(cfg); err == nil && st.Present && !st.Ready {
		*later = append(*later, laterStep{"DSH bridge", withConfig("tether dsh bridge install", cfgFlag)})
	}
	*later = append(*later, laterStep{"pairing", withConfig("tether pair", cfgFlag)})
}

func pingNode(cfg config.Node) error {
	_, err := localNode(cfg, "cursor.status", map[string]any{})
	return err
}

func nodeRelay(cfg config.Node) (setup.RelayState, error) {
	raw, err := localNode(cfg, "cursor.status", map[string]any{})
	if err != nil {
		return setup.RelayState{}, err
	}
	var st struct {
		Relay struct {
			Connected bool   `json:"connected"`
			LastError string `json:"last_error"`
			URL       string `json:"url"`
		} `json:"relay"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return setup.RelayState{}, err
	}
	return setup.RelayState{Connected: st.Relay.Connected, LastError: st.Relay.LastError, URL: st.Relay.URL}, nil
}

func rosterLine(cfg config.Node) (string, error) {
	id, err := deviceIdentity(cfg)
	if err != nil {
		return "", err
	}
	return relay.RosterLine(id.ID(), id.Public(), setupHostName()), nil
}

func posixQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func restartLoadedNode() error {
	switch setupGOOS {
	case "darwin":
		target := "gui/" + setupUID() + "/tether.daemon"
		if _, err := setupRunner.Run("launchctl", "kickstart", "-k", target); err != nil {
			return fmt.Errorf("restart launchd job: %w", err)
		}
		return nil
	case "windows":
		_, _ = setupRunner.Run("schtasks", "/End", "/TN", "tether daemon")
		if _, err := setupRunner.Run("schtasks", "/Run", "/TN", "tether daemon"); err != nil {
			return fmt.Errorf("restart scheduled task: %w", err)
		}
		return nil
	case "linux":
		if _, err := setupRunner.Run("systemctl", "--user", "restart", "tether-daemon.service"); err != nil {
			return fmt.Errorf("restart systemd user service: %w", err)
		}
		return nil
	default:
		return nil
	}
}

func relayDisplayName() string {
	name := (config.NodeRelay{}).DisplayName()
	if name == "" || (config.NodeRelay{Name: name}).Check() != nil {
		return "tether"
	}
	return name
}

func withConfig(cmd, cfgFlag string) string {
	if cfgFlag == "" {
		return cmd
	}
	return cmd + " --config " + strconv.Quote(cfgFlag)
}

func failStep(stderr io.Writer, step string, err error) int {
	fmt.Fprintf(stderr, "tether setup: %s: %v\n", step, err)
	fmt.Fprintln(stderr, "fix this and run tether setup again")
	return 1
}

func inspectCursor(cfgFlag string) (cursorState, error) {
	t, err := resolveCursor(cfgFlag, "")
	if err != nil {
		if strings.Contains(err.Error(), "no Cursor install") {
			return cursorState{Absent: true}, nil
		}
		return cursorState{}, err
	}
	if t.installer == nil {
		return cursorState{NoAdapter: true, Version: t.version, Supported: strings.Join(adapters.Versions(), ", ")}, nil
	}
	key, _ := config.ReadKeyFile(t.cfg.BridgeKeyPath())
	rep := t.installer.Verify(key)
	return cursorState{Verified: rep.OK(), Version: t.version, App: t.app, Backup: t.cfg.PatchBackupDir()}, nil
}

func applyCursorPatch(cfgFlag string, stdout, stderr io.Writer) int {
	var args []string
	if cfgFlag != "" {
		args = []string{"--config", cfgFlag}
	}
	return cursorPatch("apply", args, stdout, stderr)
}

func inspectKiro(cfg config.Node) (bridgeState, error) {
	if cfg.Kiro.Disabled {
		return bridgeState{}, nil
	}
	p := kiro.Discover(cfg.Kiro.Home, cfg.Kiro.Executable)
	if p.Executable == "" {
		return bridgeState{}, nil
	}
	fi, err := os.Stat(p.Executable)
	if err != nil || !fi.Mode().IsRegular() {
		return bridgeState{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	installed, err := p.BridgeInstalled(ctx)
	if err != nil {
		return bridgeState{Present: true, Where: p.Executable}, err
	}
	_, kerr := config.ReadKeyFile(cfg.KiroBridgeKeyPath())
	return bridgeState{Present: true, Ready: installed && kerr == nil, Where: p.Executable}, nil
}

func installKiroForSetup(cfg config.Node) error {
	p := kiro.Discover(cfg.Kiro.Home, cfg.Kiro.Executable)
	return installKiroBridge(context.Background(), p, cfg, cfg.KiroBridgeKeyPath())
}

func inspectDSH(cfg config.Node) (bridgeState, error) {
	if cfg.DSH.Disabled {
		return bridgeState{}, nil
	}
	p := dsh.Discover(cfg.DSH.Home, cfg.DSH.Profile, cfg.DSH.Executable)
	if p.Home == "" {
		return bridgeState{}, nil
	}
	fi, err := os.Stat(p.Home)
	if err != nil || !fi.IsDir() {
		return bridgeState{}, nil
	}
	st := dsh.CheckBundle(cfg)
	return bridgeState{Present: true, Ready: st.State == "current", Where: p.Home}, nil
}

func installDSHForSetup(cfg config.Node) error {
	p := dsh.Discover(cfg.DSH.Home, cfg.DSH.Profile, cfg.DSH.Executable)
	return dsh.Install(cfg, p.Home, p.Profile)
}
