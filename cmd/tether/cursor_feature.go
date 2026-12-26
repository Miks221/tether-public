package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
	"github.com/Miks221/tether-public/internal/plugin"
)

func cursorFeature(args []string, stdout, stderr io.Writer) int {
	flags, rest := splitFeatureArgs(args)
	c := newCLIFlags("cursor patch feature", stderr)
	appFlag := c.fs.String("app", "", "Cursor resources/app directory")
	if err := c.fs.Parse(flags); err != nil {
		return 2
	}
	if len(rest) == 0 {
		fmt.Fprint(stderr, "tether cursor patch feature: want list, on NAME or off NAME\n")
		return 2
	}
	verb, name := rest[0], ""
	switch verb {
	case "list":
		if len(rest) != 1 {
			fmt.Fprintf(stderr, "tether cursor patch feature: unexpected argument %q\n", rest[1])
			return 2
		}
	case "on", "off":
		if len(rest) != 2 || !adapters.PublicFeature(rest[1]) {
			fmt.Fprintf(stderr, "tether cursor patch feature: %s\n", adapters.PublicFeatureError())
			return 2
		}
		name = rest[1]
	default:
		fmt.Fprint(stderr, "tether cursor patch feature: want list, on NAME or off NAME\n")
		return 2
	}
	if c.target().remote() {
		return featureRemote(c, verb, name, stdout, stderr)
	}
	return featureLocal(c, verb, name, *appFlag, stdout, stderr)
}

// cursorExtension turns the switch over the ticked points on or off: on
// writes every ticked point, off restores what they changed and keeps the
// ticks.
func cursorExtension(args []string, stdout, stderr io.Writer) int {
	flags, rest := splitFeatureArgs(args)
	c := newCLIFlags("cursor patch extension", stderr)
	appFlag := c.fs.String("app", "", "Cursor resources/app directory")
	if err := c.fs.Parse(flags); err != nil {
		return 2
	}
	if len(rest) != 1 || (rest[0] != "on" && rest[0] != "off") {
		fmt.Fprint(stderr, "tether cursor patch extension: want on or off\n")
		return 2
	}
	if c.target().remote() {
		return featureRemote(c, rest[0], adapters.Extension, stdout, stderr)
	}
	return featureLocal(c, rest[0], adapters.Extension, *appFlag, stdout, stderr)
}

// heldHint follows a tick recorded while the switch is off.
const heldHint = "扩展能力关着，打开后生效"

func switchWord(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

func splitFeatureArgs(args []string) (flags, rest []string) {
	took := map[string]bool{"--node": true, "--relay": true, "--node-id": true, "--config": true, "--app": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			name, _, cut := strings.Cut(a, "=")
			if !cut && took[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		rest = append(rest, a)
	}
	return flags, rest
}

func featureRemote(c cliCommon, verb, name string, stdout, stderr io.Writer) int {
	action := "cursor.status"
	var actionArgs any
	if verb != "list" {
		action = "cursor.patch.feature"
		actionArgs = map[string]any{"name": name, "on": verb == "on"}
	}
	relayHost, nodeID, err := c.relayTarget()
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	base, err := c.nodeURL()
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	var res json.RawMessage
	switch {
	case base != nil:
		res, err = callRemote(cfg, base, action, actionArgs)
	case c.target().viaRelay():
		res, err = callRelay(cfg, relayHost, nodeID, action, actionArgs)
	default:
		res, err = callNode(cfg, action, actionArgs)
	}
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	if *c.asJSON {
		fmt.Fprintln(stdout, string(res))
		return 0
	}
	printFeatureResult(stdout, verb, res)
	return 0
}

func printFeatureResult(w io.Writer, verb string, res json.RawMessage) {
	if verb == "list" {
		var st struct {
			Features  map[string]string `json:"patch_features"`
			Extension *bool             `json:"patch_extension"`
			Resign    string            `json:"resign"`
		}
		_ = json.Unmarshal(res, &st)
		sig := st.Resign
		if sig == "" {
			sig = "off"
		}
		writeFeatureLines(w, st.Features, st.Extension, sig, false, false)
		return
	}
	var st struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	_ = json.Unmarshal(res, &st)
	printSwitched(w, st.Name, st.Status)
}

// printSwitched is the answer to feature on/off and extension on/off.
func printSwitched(w io.Writer, name, status string) {
	if name != "" {
		fmt.Fprintf(w, "%s %s\n", name, status)
	}
	if status == adapters.FeatureHeld {
		fmt.Fprintln(w, heldHint)
		return
	}
	fmt.Fprintln(w, "restart Cursor to load it")
}

func featureLocal(c cliCommon, verb, name, appFlag string, stdout, stderr io.Writer) int {
	cfgFlag := ""
	if c.cfg != nil {
		cfgFlag = *c.cfg
	}
	cfg, _, _, err := loadConfig(cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	if verb == "list" {
		kind, official, show := "off", false, false
		if t, err := resolveCursor(cfgFlag, appFlag); err == nil {
			if bundle, ok := featureop.Bundle(t.app); ok {
				kind, official, show = signatureOf(bundle, f.SignIdentity, f.Resigned)
			}
		}
		ext := f.Extension
		writeFeatureLines(stdout, featureStatuses(f), &ext, kind, show, official)
		return 0
	}
	cfg, app, err := resolveApp(cfgFlag, appFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	lk, err := lockInstall(cfg, app)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	defer lk.Release()
	if err := recoverInstall(lk, cfg, stderr, "tether cursor patch feature"); err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	t, err := targetAt(cfg, app)
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	if t.installer == nil {
		fmt.Fprintf(stderr, "tether cursor: Cursor %s has no adapter\n", t.version)
		return 1
	}
	if f, err = patchfile.Load(t.cfg.CursorPatchPath()); err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	ext := name == adapters.Extension
	names, on := f.Features, f.Extension
	if ext {
		on = verb == "on"
	} else {
		names = withoutFeature(f.Features, name)
		if verb == "on" {
			names = append(names, name)
		}
	}
	// A tick under an off switch is only recorded; nothing is rebuilt.
	if !ext && !f.Extension {
		f.Features = names
		if err := patchfile.Save(t.cfg.CursorPatchPath(), f); err != nil {
			fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
			return 1
		}
		printSwitched(stdout, name, featureStatuses(f)[name])
		return 0
	}
	if verb == "on" {
		key, _ := config.ReadKeyFile(t.cfg.BridgeKeyPath())
		if !t.installer.Verify(key).Patched {
			fmt.Fprint(stderr, "tether cursor patch feature: bridge patch not applied\n")
			return 1
		}
	}
	plan, uerr := plugin.LoadPatchPlan(t.cfg)
	if uerr != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", uerr)
		return 1
	}
	units := plan.Units
	effective := plan.Effective(names, on)
	feats := enabledAdapterFeatures(t, effective)
	will := featureop.ManagedWrite(runtime.GOOS, featureWillWrite(t, feats), units, t.installer)
	g := patchGuard(t, f, will)
	g.Lock = lk
	g.Warn = guardWarn(stderr, "tether cursor patch feature")
	var rep adapters.Report
	var hold *adapters.PendingKey
	var login moltenlogin.Plan
	delay := featureop.Need(g.GOOS, g.WillWrite, g.Resigned)
	g.Commit = func() error {
		if delay {
			if err := hold.Commit(); err != nil {
				return err
			}
		}
		if err := login.Apply(t.cfg.MoltenLoginKeyPath()); err != nil {
			if delay && hold != nil {
				hold.Abort()
			}
			return err
		}
		f.Features = names
		f.Extension = on
		storeFeatureStates(&f, rep.Features)
		if delay {
			f.Resigned = true
		}
		if err := patchfile.Save(t.cfg.CursorPatchPath(), f); err != nil {
			if delay {
				hold.Abort()
			}
			return err
		}
		return nil
	}
	if delay {
		g.Release = func() { hold.Release() }
	}
	err = featureop.Guard(context.Background(), g, func() error {
		var perr error
		login, perr = prepareLogin(t, effective, feats)
		if perr != nil {
			return perr
		}
		opt := adapters.RebuildOptions{
			Units:     units,
			Features:  feats,
			FeatureOS: runtime.GOOS,
			StateDir:  filepath.Join(t.cfg.Paths.State, "plugins"),
			Transform: func(ctx context.Context, id, unit string, files []adapters.TransformFile) error {
				return plugin.TransformOffline(ctx, t.cfg, id, unit, files)
			},
		}
		var rerr error
		if delay {
			rep, hold, rerr = adapters.ApplyFreshHeld(context.Background(), t.installer, "ws://"+t.cfg.Listen.Local+"/bridge", t.cfg.BridgeKeyPath(), opt)
			return rerr
		}
		rep, rerr = adapters.ApplyFreshOptions(context.Background(), t.installer, "ws://"+t.cfg.Listen.Local+"/bridge", t.cfg.BridgeKeyPath(), opt)
		return rerr
	})
	if err != nil && hold != nil {
		hold.Abort()
	}
	if err != nil {
		fmt.Fprintf(stderr, "tether cursor patch feature: %v\n", err)
		return 1
	}
	if ext {
		printSwitched(stdout, name, switchWord(on))
		return 0
	}
	printSwitched(stdout, name, f.Status[name])
	return 0
}

// signCommand is the codesign runner. Tests set it; production uses Exec.
var signCommand featureop.Command

// revertCommitted is nil in production. Tests stop revert at the end of
// its Commit, just before the committed marker, to stand in for a crash.
var revertCommitted func()

// testFeatures replaces the adapter catalog in tests. Production leaves it nil.
var testFeatures func(version string) []adapters.Feature

func signRun() featureop.Command {
	if signCommand != nil {
		return signCommand
	}
	return featureop.Exec
}

func signatureOf(bundle, identity string, resigned bool) (kind string, official, show bool) {
	kind, official = featureop.SignatureKind(context.Background(), bundle, identity, resigned, signRun())
	show = kind == "configured" || kind == "official"
	return kind, official, show
}

func prepareLogin(t cursorTarget, names []string, feats []adapters.Feature) (moltenlogin.Plan, error) {
	plan, err := moltenlogin.Prepare(t.cfg.MoltenLoginKeyPath(), true, loginApplies(t, feats), names)
	if err != nil {
		return plan, err
	}
	moltenlogin.Stamp(feats, "ws://"+t.cfg.Listen.Local+"/molten-login", plan.Key)
	return plan, nil
}

func loginApplies(t cursorTarget, feats []adapters.Feature) bool {
	p, ok := t.installer.(interface {
		PreviewFeatures(version, goos string, features []adapters.Feature) ([]adapters.Feature, []adapters.FeatureState)
	})
	if !ok {
		return false
	}
	apply, _ := p.PreviewFeatures(t.version, runtime.GOOS, feats)
	return moltenlogin.Applies(apply)
}

func featureWillWrite(t cursorTarget, feats []adapters.Feature) bool {
	p, ok := t.installer.(interface {
		PreviewFeatures(version, goos string, features []adapters.Feature) ([]adapters.Feature, []adapters.FeatureState)
	})
	if !ok {
		return false
	}
	apply, _ := p.PreviewFeatures(t.version, runtime.GOOS, feats)
	return len(apply) > 0
}

func patchGuard(t cursorTarget, f patchfile.File, will bool) featureop.GuardRequest {
	bundle, _ := featureop.Bundle(t.app)
	return featureop.GuardRequest{
		GOOS: runtime.GOOS, Bundle: bundle, Identity: f.SignIdentity,
		Resigned: f.Resigned, WillWrite: will, Order: featureop.OrderFor(t.version),
		SnapDir: t.cfg.Paths.State, Sides: guardSides(t.cfg), Run: signRun(),
	}
}

// lockInstall waits for the install lock the node takes too.
// cursor-patch.json is read for a write only while it is held.
func lockInstall(cfg config.Node, app string) (*featureop.Lock, error) {
	return featureop.LockInstall(context.Background(), app, cfg.Paths.State)
}

// recoverInstall puts back, under the held lock, a snapshot an interrupted
// write left, before the caller reads cursor-patch.json or picks the
// installer. One it cannot read as this install's is reported and left.
func recoverInstall(lk *featureop.Lock, cfg config.Node, stderr io.Writer, prefix string) error {
	err := featureop.RecoverHeld(lk, guardSides(cfg)...)
	if err != nil && featureop.OnlyUnknown(err) {
		guardWarn(stderr, prefix)(err)
		return nil
	}
	return err
}

// guardWarn prints a snapshot Guard left in place, by its absolute path.
func guardWarn(stderr io.Writer, prefix string) func(error) {
	return func(err error) { fmt.Fprintf(stderr, "%s: warning: %v\n", prefix, err) }
}

// guardSides are the files outside the bundle a guarded write changes.
// The node passes the same list.
func guardSides(cfg config.Node) []string {
	return []string{cfg.PatchBackupDir(), cfg.BridgeKeyPath(), cfg.CursorPatchPath(), cfg.MoltenLoginKeyPath()}
}

// storeFeatureStates sets the status of each feature in f.Features from a
// write's report: one written into the package is pending-restart (every
// such write rotates bridge.key), one the preview left out keeps the
// reason it gave, and one the report does not name is unsupported. Under
// an off switch every tick is off. The node stores the same statuses.
func storeFeatureStates(f *patchfile.File, states []adapters.FeatureState) {
	if f.Status == nil {
		f.Status = map[string]string{}
	}
	seen := map[string]bool{}
	for _, st := range states {
		seen[st.Name] = true
		status := st.Status
		if status == adapters.FeatureApplied {
			status = adapters.FeaturePendingRestart
		}
		f.Status[st.Name] = status
	}
	for _, n := range f.Features {
		switch {
		case !f.Extension:
			f.Status[n] = adapters.FeatureOff
		case !seen[n]:
			f.Status[n] = adapters.FeatureUnsupported
		}
	}
}

// applyPatch replays the enabled features on the same resign path as
// feature on and feature off. The caller holds lk and has recovered under
// it, so cursor-patch.json matches the package. The commit saves the
// statuses this write reports, with the owner's list kept as it is.
func applyPatch(t cursorTarget, lk *featureop.Lock, plan plugin.PatchPlan, stderr io.Writer) (adapters.Report, error) {
	f, err := patchfile.Load(t.cfg.CursorPatchPath())
	if err != nil {
		return adapters.Report{}, err
	}
	units := plan.Units
	feats := enabledAdapterFeatures(t, plan.Effective(f.Features, f.Extension))
	will := featureop.ManagedWrite(runtime.GOOS, featureWillWrite(t, feats), units, t.installer)
	g := patchGuard(t, f, will)
	g.Lock = lk
	g.Warn = guardWarn(stderr, "tether cursor patch apply")
	var rep adapters.Report
	var hold *adapters.PendingKey
	var login moltenlogin.Plan
	delay := featureop.Need(runtime.GOOS, will, f.Resigned)
	g.Commit = func() error {
		if delay {
			if err := hold.Commit(); err != nil {
				return err
			}
		}
		if err := login.Apply(t.cfg.MoltenLoginKeyPath()); err != nil {
			if delay && hold != nil {
				hold.Abort()
			}
			return err
		}
		next := f.Clone()
		storeFeatureStates(&next, rep.Features)
		if delay {
			next.Resigned = true
		}
		if next.Equal(f) {
			return nil
		}
		if err := patchfile.Save(t.cfg.CursorPatchPath(), next); err != nil {
			if delay {
				hold.Abort()
			}
			return err
		}
		return nil
	}
	if delay {
		g.Release = func() { hold.Release() }
	}
	err = featureop.Guard(context.Background(), g, func() error {
		var perr error
		login, perr = prepareLogin(t, f.Effective(), feats)
		if perr != nil {
			return perr
		}
		opt := adapters.RebuildOptions{
			Units:     units,
			Features:  feats,
			FeatureOS: runtime.GOOS,
			StateDir:  filepath.Join(t.cfg.Paths.State, "plugins"),
			Transform: func(ctx context.Context, id, unit string, files []adapters.TransformFile) error {
				return plugin.TransformOffline(ctx, t.cfg, id, unit, files)
			},
		}
		var rerr error
		if delay {
			rep, hold, rerr = adapters.ApplyFreshHeld(context.Background(), t.installer, "ws://"+t.cfg.Listen.Local+"/bridge", t.cfg.BridgeKeyPath(), opt)
			return rerr
		}
		rep, rerr = adapters.ApplyFreshOptions(context.Background(), t.installer, "ws://"+t.cfg.Listen.Local+"/bridge", t.cfg.BridgeKeyPath(), opt)
		return rerr
	})
	if err != nil && hold != nil {
		hold.Abort()
	}
	if err != nil {
		return rep, err
	}
	return rep, nil
}

func enabledAdapterFeatures(t cursorTarget, names []string) []adapters.Feature {
	if runtime.GOOS == "windows" {
		return nil
	}
	var all []adapters.Feature
	if testFeatures != nil {
		all = testFeatures(t.version)
	} else if a, ok := adapters.For(t.version); ok && a.Features != nil {
		all = a.Features()
	}
	want := map[string]bool{}
	for _, n := range names {
		want[n] = true
	}
	var out []adapters.Feature
	for _, f := range all {
		if want[f.Name] {
			out = append(out, f)
		}
	}
	return out
}

func withoutFeature(names []string, drop string) []string {
	out := make([]string, 0, len(names))
	for _, n := range names {
		if n != drop {
			out = append(out, n)
		}
	}
	return out
}

// featureStatuses is every public point's word: off when not ticked, held
// when ticked under an off switch, otherwise its saved status. The node
// reports the same words.
func featureStatuses(f patchfile.File) map[string]string {
	out := map[string]string{}
	for _, name := range adapters.PublicFeatureNames() {
		switch {
		case !f.Has(name):
			out[name] = adapters.FeatureOff
		case !f.Extension:
			out[name] = adapters.FeatureHeld
		case f.Status[name] == "":
			out[name] = adapters.FeatureUnsupported
		default:
			out[name] = f.Status[name]
		}
	}
	return out
}

// writeFeatureLines prints the switch (when known), every public point and
// the signature.
func writeFeatureLines(w io.Writer, features map[string]string, ext *bool, signature string, showOfficial, official bool) {
	if signature == "unreadable" {
		fmt.Fprintf(w, "%s unreadable\n", adapters.Extension)
		for _, name := range adapters.PublicFeatureNames() {
			fmt.Fprintf(w, "%s unreadable\n", name)
		}
		fmt.Fprintln(w, "signature: unreadable")
		return
	}
	if ext != nil {
		fmt.Fprintf(w, "%s %s\n", adapters.Extension, switchWord(*ext))
	}
	for _, name := range adapters.PublicFeatureNames() {
		st := adapters.FeatureOff
		if features != nil && features[name] != "" {
			st = features[name]
		}
		fmt.Fprintf(w, "%s %s\n", name, st)
	}
	if signature == "" {
		signature = "off"
	}
	fmt.Fprintf(w, "signature: %s\n", signature)
	if showOfficial {
		fmt.Fprintf(w, "official: %t\n", official)
	}
}

func printVerify(w io.Writer, t cursorTarget, rep adapters.Report, asJSON bool) {
	f, ferr := patchfile.Load(t.cfg.CursorPatchPath())
	if ferr != nil {
		if asJSON {
			view := struct {
				adapters.Report
				PatchFile string `json:"patch_file"`
			}{Report: rep, PatchFile: ferr.Error()}
			raw, _ := json.MarshalIndent(view, "", "  ")
			fmt.Fprintln(w, string(raw))
			return
		}
		printReport(w, rep, false)
		fmt.Fprintf(w, "cursor-patch.json: %s\n", ferr.Error())
		return
	}
	features := featureStatuses(f)
	ext := f.Extension
	kind, official, show := "off", false, false
	if bundle, ok := featureop.Bundle(t.app); ok {
		kind, official, show = signatureOf(bundle, f.SignIdentity, f.Resigned)
	}
	if asJSON {
		off := official
		view := struct {
			adapters.Report
			PatchFeatures  map[string]string `json:"patch_features"`
			PatchExtension bool              `json:"patch_extension"`
			Signature      string            `json:"signature"`
			Official       *bool             `json:"official,omitempty"`
		}{Report: rep, PatchFeatures: features, PatchExtension: ext, Signature: kind}
		if show {
			view.Official = &off
		}
		raw, _ := json.MarshalIndent(view, "", "  ")
		fmt.Fprintln(w, string(raw))
		return
	}
	printReport(w, rep, false)
	writeFeatureLines(w, features, &ext, kind, show, official)
}
