package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"        // registers the 3.23.12 adapter
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24"        // registers the 3.32.24 adapter
	_ "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten" // registers the 3.32.25 Molten spec
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
	"github.com/Miks221/tether-public/internal/plugin"
)

const cursorUsage = `usage:
  tether cursor patch apply  [--config F] [--app DIR]   install / refresh the bridge (rotates the bridge key)
  tether cursor patch verify [--config F] [--app DIR] [--json]
  tether cursor patch revert [--config F] [--app DIR]   restore the original files byte for byte
  tether cursor patch feature list|on|off [NAME] [--config F] [--app DIR] [--json]
  tether cursor patch extension on|off [--config F] [--app DIR] [--json]
                             extension is the switch over the ticked points; while it is off a tick is only recorded
                             local switches write the install directly; --node / --relay call cursor.patch.feature
  tether cursor verify       [--config F] [--app DIR] [--json]
  tether cursor reload       [--config F] [--json]   reload every Cursor window through its bridge (not one that is generating)
  tether cursor inspect      [--config F] [--json] [--selector CSS [--fiber N] | --services]
                             what the bridge finds in each window: counts, class names, ids; never text
  tether cursor hold         [--config F] [--json] [--for 45m] [--reason maintenance]
                             maintenance: the node starts no Cursor and closes state.vscdb until release or --for (1m to 6h)
  tether cursor release      [--config F] [--json]
  tether cursor subagents on|off|status [--config F] [--json]
                             on: Cursor's subagents may use every non-Max variant of the models
                             switched on in Cursor's settings (fast ones cost more); off by default
--app is Cursor's resources/app directory (default: next to cursor.executable).
reload, inspect, hold and release run on the node of this computer only; subagents also takes --node / --relay.
hold and release exit 0 once in effect (with the node down they write the hold file), 1 on failure, 2 on a usage error.
`

const windowToolsLocal = "the node reloads and inspects the Cursor windows of its own computer only"

func cmdCursor(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, cursorUsage)
		return 2
	}
	switch {
	case args[0] == "verify":
		return cursorPatch("verify-all", args[1:], stdout, stderr)
	case args[0] == "reload":
		c := newLocalCLIFlags("cursor reload", windowToolsLocal, stderr)
		return cliRun("cursor reload", c, args[1:], stdout, stderr, noArgs("cursor.reload", nil), printReload)
	case args[0] == "inspect":
		c := newLocalCLIFlags("cursor inspect", windowToolsLocal, stderr)
		selector := c.fs.String("selector", "", "probe what this CSS selector finds instead of the overview")
		fiber := c.fs.Int("fiber", 0, "with --selector: the React props up to this many levels above each node (names, booleans, ids; never text)")
		services := c.fs.Bool("services", false, "list the names of the Cursor services an agent window offers")
		build := func(rest []string) (string, any, error) {
			if len(rest) > 0 {
				return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
			}
			return "cursor.inspect", map[string]any{"selector": *selector, "fiber": *fiber, "services": *services}, nil
		}
		return cliRun("cursor inspect", c, args[1:], stdout, stderr, build, printInspect)
	case args[0] == "hold" || args[0] == "release":
		return cursorHold(args[0], args[1:], stdout, stderr)
	case args[0] == "subagents":
		return cmdCursorSubagents(args[1:], stdout, stderr)
	case args[0] == "patch" && len(args) > 1 && args[1] == "feature":
		return cursorFeature(args[2:], stdout, stderr)
	case args[0] == "patch" && len(args) > 1 && args[1] == adapters.Extension:
		return cursorExtension(args[2:], stdout, stderr)
	case args[0] == "patch" && len(args) > 1 && (args[1] == "apply" || args[1] == "verify" || args[1] == "revert"):
		return cursorPatch(args[1], args[2:], stdout, stderr)
	}
	fmt.Fprint(stderr, cursorUsage)
	return 2
}

type cursorTarget struct {
	cfg       config.Node
	app       string
	version   string
	installer adapters.Installer
}

func resolveCursor(cfgFlag, appFlag string) (cursorTarget, error) {
	cfg, app, err := resolveApp(cfgFlag, appFlag)
	if err != nil {
		return cursorTarget{}, err
	}
	return targetAt(cfg, app)
}

// resolveApp is the config and the resources/app directory of the install,
// found without reading anything inside it: a write locks and recovers
// that directory before it reads product.json.
func resolveApp(cfgFlag, appFlag string) (config.Node, string, error) {
	cfg, _, _, err := loadConfig(cfgFlag)
	if err != nil {
		return config.Node{}, "", err
	}
	app := appFlag
	if app == "" {
		app = launch.AppDir(launch.Resolve(cfg.Cursor.Executable))
	}
	if abs, err := filepath.Abs(app); err == nil {
		app = abs
	}
	return cfg, app, nil
}

// targetAt reads product.json of app and picks the adapter for it.
func targetAt(cfg config.Node, app string) (cursorTarget, error) {
	raw, err := os.ReadFile(filepath.Join(app, "product.json"))
	if err != nil {
		return cursorTarget{}, fmt.Errorf("no Cursor install at %s: %w", app, err)
	}
	var p struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.Version == "" {
		return cursorTarget{}, fmt.Errorf("%s/product.json has no version", app)
	}
	t := cursorTarget{cfg: cfg, app: app, version: p.Version}
	if a, ok := adapters.For(p.Version); ok {
		t.installer = a.NewInstaller(app, filepath.Join(cfg.PatchBackupDir(), a.Version))
	}
	return t, nil
}

// backedInstaller is the installer that holds this install's patch backup:
// the installed version's, or, after Cursor updated itself in place, the
// adapter of the version the patch was applied to (its Revert then removes
// the patch's own files and the stale backup without touching Cursor's).
func backedInstaller(t cursorTarget) adapters.Installer {
	if t.installer != nil && t.installer.Backed() {
		return t.installer
	}
	for _, v := range adapters.Versions() {
		a, ok := adapters.For(v)
		if !ok || a.NewInstaller == nil {
			continue
		}
		if in := a.NewInstaller(t.app, filepath.Join(t.cfg.PatchBackupDir(), a.Version)); in.Backed() {
			return in
		}
	}
	return nil
}

func cursorPatch(verb string, args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("cursor "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml")
	appFlag := fs.String("app", "", "Cursor resources/app directory")
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	// apply and revert decide from product.json, cursor-patch.json and the
	// backup. All are read after the install lock is held and an
	// interrupted write's snapshot is put back, so the decision is made on
	// the restored state.
	var t cursorTarget
	var lk *featureop.Lock
	if verb == "apply" || verb == "revert" {
		prefix := "tether cursor patch " + verb
		cfg, app, err := resolveApp(*cfgFlag, *appFlag)
		if err != nil {
			fmt.Fprintf(stderr, "tether cursor: %v\n", err)
			return 1
		}
		if lk, err = lockInstall(cfg, app); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", prefix, err)
			return 1
		}
		defer lk.Release()
		if err := recoverInstall(lk, cfg, stderr, prefix); err != nil {
			fmt.Fprintf(stderr, "%s: %v\n", prefix, err)
			return 1
		}
		if t, err = targetAt(cfg, app); err != nil {
			fmt.Fprintf(stderr, "tether cursor: %v\n", err)
			return 1
		}
	} else {
		var err error
		if t, err = resolveCursor(*cfgFlag, *appFlag); err != nil {
			fmt.Fprintf(stderr, "tether cursor: %v\n", err)
			return 1
		}
	}
	if verb == "revert" {
		in := backedInstaller(t)
		if in == nil {
			fmt.Fprintf(stderr, "tether cursor patch revert: no tether patch backup under %s; nothing to revert\n", t.cfg.PatchBackupDir())
			return 1
		}
		t.installer = in
	}
	if t.installer == nil {
		msg := fmt.Sprintf("Cursor %s has no adapter (supported: %s); patch apply is refused, files untouched", t.version, strings.Join(adapters.Versions(), ", "))
		if verb == "verify-all" {
			fmt.Fprintf(stdout, "%s\ndegraded: only hooks, deeplink and read-only history are available\n", msg)
		} else {
			fmt.Fprintf(stderr, "tether cursor: %s\n", msg)
		}
		return 1
	}
	keyPath := t.cfg.BridgeKeyPath()
	switch verb {
	case "apply":
		plan, uerr := plugin.LoadPatchPlan(t.cfg)
		if uerr != nil {
			fmt.Fprintf(stderr, "tether cursor patch apply: %v\n", uerr)
			return 1
		}
		if len(plan.Units) > 0 {
			fmt.Fprintln(stdout, "re-applying enabled patch units:")
			for _, u := range plan.Units {
				fmt.Fprintf(stdout, "  %s/%s (%s)\n", u.Plugin, u.ID, u.Needs)
			}
		}
		rep, err := applyPatch(t, lk, plan, stderr)
		if err != nil {
			fmt.Fprintf(stderr, "tether cursor patch apply: %v\n", err)
			if rep.Status == "cursor-updated" {
				fmt.Fprintln(stderr, "status: cursor-updated")
				if len(rep.Units) > 0 {
					fmt.Fprintf(stderr, "units not re-applied: %s\n", strings.Join(rep.Units, ", "))
				}
			}
			return 1
		}
		printReport(stdout, rep, *asJSON)
		fmt.Fprintln(stdout, "reload the Cursor window (tether cursor reload while a bridge is connected, or by hand) to load the bridge; the node picks up the new key on its next bridge connection")
		return exitFor(rep)
	case "revert":
		patchPath := t.cfg.CursorPatchPath()
		f, ferr := patchfile.Load(patchPath)
		if ferr != nil {
			fmt.Fprintf(stderr, "tether cursor patch revert: %v\n", ferr)
			return 1
		}
		_, statErr := os.Stat(patchPath)
		hadFile := statErr == nil
		g := patchGuard(t, f, featureop.ManagedWrite(runtime.GOOS, false, nil, t.installer))
		g.Lock = lk
		g.Warn = guardWarn(stderr, "tether cursor patch revert")
		// bridge.key goes in Commit, before the committed marker: a crash
		// before the marker puts it back with the bundle, one after finds
		// it already gone. Without a snapshot to put it back, a key that
		// cannot be removed does not fail the revert.
		guarded := featureop.Need(g.GOOS, g.WillWrite, g.Resigned)
		g.Commit = func() error {
			if hadFile {
				f.Resigned = guarded || f.Resigned
				f.Features = nil
				f.Status = nil
				f.AutoVersion = ""
				f.AutoAttempt = ""
				f.AutoWait = ""
				if err := patchfile.Save(patchPath, f); err != nil {
					return err
				}
			}
			if err := os.Remove(keyPath); err != nil && !errors.Is(err, os.ErrNotExist) && guarded {
				return err
			}
			if revertCommitted != nil {
				revertCommitted()
			}
			return nil
		}
		var rep adapters.Report
		err := featureop.Guard(context.Background(), g, func() error {
			var rerr error
			rep, rerr = t.installer.Revert()
			return rerr
		})
		if err != nil {
			fmt.Fprintf(stderr, "tether cursor patch revert: %v\n", err)
			return 1
		}
		printReport(stdout, rep, *asJSON)
		return 0
	}
	key, _ := config.ReadKeyFile(keyPath)
	rep := t.installer.Verify(key)
	if verb == "verify" {
		printVerify(stdout, t, rep, *asJSON)
		return exitFor(rep)
	}
	// verify-all: the patch plus what the running Cursor and node report
	extra := map[string]any{"cursor_version": t.version, "adapter": rep.Version, "patch_ok": rep.OK()}
	if bridge, ok := nodeBridgeConnected(t.cfg); ok {
		extra["bridge_connected"] = bridge
	}
	if port := t.cfg.Cursor.DebugPort; port > 0 {
		extra["warning"] = config.DebugPortWarning
		if n, ok := devtoolsTargets(port); ok {
			extra["devtools_targets"] = n
		}
	}
	if *asJSON {
		raw, _ := json.MarshalIndent(map[string]any{"patch": rep, "runtime": extra}, "", "  ")
		fmt.Fprintln(stdout, string(raw))
	} else {
		printReport(stdout, rep, false)
		for k, v := range extra {
			fmt.Fprintf(stdout, "  %s: %v\n", k, v)
		}
		if !rep.OK() {
			fmt.Fprintln(stdout, "degraded: only hooks, deeplink and read-only history are available until the patch verifies")
		}
	}
	return exitFor(rep)
}

func printReport(w io.Writer, rep adapters.Report, asJSON bool) {
	if asJSON {
		raw, _ := json.MarshalIndent(rep, "", "  ")
		fmt.Fprintln(w, string(raw))
		return
	}
	state := "not patched"
	if rep.Patched {
		state = "patched"
	}
	fmt.Fprintf(w, "Cursor %s: %s\n", rep.Version, state)
	if rep.Status != "" {
		fmt.Fprintf(w, "status: %s\n", rep.Status)
	}
	if len(rep.Units) > 0 {
		fmt.Fprintf(w, "units: %s\n", strings.Join(rep.Units, ", "))
	}
	for _, f := range rep.Files {
		fmt.Fprintf(w, "  %-60s %s\n", f.Path, f.State)
	}
	for _, p := range rep.Problems {
		fmt.Fprintf(w, "  problem: %s\n", p)
	}
	for _, msg := range rep.Warnings {
		fmt.Fprintf(w, "  warning: %s\n", msg)
	}
}

type windowAnswer struct {
	Window    int             `json:"window"`
	Workspace string          `json:"workspace"`
	Result    json.RawMessage `json:"result"`
	Error     string          `json:"error"`
}

// printWindows prints the answers of cursor.reload or cursor.inspect, one
// window after another; done prints a window's result.
func printWindows(w io.Writer, res json.RawMessage, done func(io.Writer, json.RawMessage)) {
	var list []windowAnswer
	_ = json.Unmarshal(res, &list)
	for _, r := range list {
		fmt.Fprintf(w, "window %d %s\n", r.Window, printable(r.Workspace))
		if r.Error != "" {
			fmt.Fprintf(w, "  not done: %s\n", printable(r.Error))
			continue
		}
		done(w, r.Result)
	}
}

// A successful RPC can still report failure for every window.
func windowExitCode(res json.RawMessage) int {
	var list []windowAnswer
	if json.Unmarshal(res, &list) != nil || len(list) == 0 {
		return 1
	}
	for _, r := range list {
		if r.Error == "" {
			return 0
		}
	}
	return 1
}

func printReload(w io.Writer, res json.RawMessage) {
	printWindows(w, res, func(w io.Writer, _ json.RawMessage) { fmt.Fprintln(w, "  reloading") })
}

func printInspect(w io.Writer, res json.RawMessage) {
	printWindows(w, res, func(w io.Writer, result json.RawMessage) {
		var v any
		_ = json.Unmarshal(result, &v)
		raw, _ := json.MarshalIndent(v, "  ", "  ")
		fmt.Fprintf(w, "  %s\n", printable(string(raw)))
	})
}

func exitFor(rep adapters.Report) int {
	if rep.OK() {
		return 0
	}
	return 1
}

var probeHTTP = &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{Proxy: nil}}

func nodeBridgeConnected(cfg config.Node) (bool, bool) {
	resp, err := probeHTTP.Get("http://" + cfg.Listen.Local + "/healthz")
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	var h struct {
		BridgeConnected bool `json:"bridge_connected"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&h) != nil {
		return false, false
	}
	return h.BridgeConnected, true
}

// devtoolsTargets lists DevTools targets on the loopback debug port (read
// only; nothing is driven through it).
func devtoolsTargets(port int) (int, bool) {
	resp, err := probeHTTP.Get("http://127.0.0.1:" + strconv.Itoa(port) + "/json/list")
	if err != nil {
		return 0, false
	}
	defer resp.Body.Close()
	var targets []json.RawMessage
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&targets) != nil {
		return 0, false
	}
	return len(targets), true
}
