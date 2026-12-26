package node

import (
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_23_12"
	"github.com/Miks221/tether-public/internal/plugin"
)

func TestPluginPatchUnitThroughTheHost(t *testing.T) {
	bin := buildFakePlugin(t)
	cfg := testConfig(t)
	cfg.Cursor.PatchBridge = true
	app := sampleInstall(t, &cfg)
	keyHex := strings.Repeat("ab", 32)
	key, err := hex.DecodeString(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	in := v3_23_12.New(app, filepath.Join(cfg.PatchBackupDir(), v3_23_12.Version))
	if _, err := in.Apply(adapters.ApplyOptions{BridgeURL: "ws://" + cfg.Listen.Local + "/bridge", Key: key}); err != nil {
		t.Fatal(err)
	}
	writeBridgeKey(t, cfg, keyHex)
	ext := filepath.Join(app, "out", "vs", "workbench", "api", "node", "extensionHostProcess.js")
	original, err := os.ReadFile(ext)
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	// This legacy fixture is a loose resources/app tree, not a macOS
	// bundle. The signed bundle case has its own fixture below.
	n.setFeatureHooks(&featureHooks{goos: "linux"})

	ondemand := stageFake(t, bin, "ondemand", "on-demand", "30s", []string{"cursor.patch"},
		"[[patch_unit]]\nid = \"mark\"\nfiles = [\"out/vs/workbench/api/node/extensionHostProcess.js\"]\nneeds = \"reload\"\n")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": ondemand}); err == nil || !strings.Contains(err.Error(), "patch_unit") {
		t.Fatalf("on-demand unit: %v", err)
	}

	denied := stageFake(t, bin, "nopatch", "on-demand", "30s", []string{"cursor.info"}, "")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": denied}); err != nil {
		t.Fatal(err)
	}
	if _, err := pluginCall(n, Caller{}, "plugin.nopatch.patch", map[string]any{"enabled": true}); err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("permission: %v", err)
	}
	if body, err := os.ReadFile(ext); err != nil || string(body) != string(original) {
		t.Fatal("a denied patch wrote the install")
	}

	dir := stageFake(t, bin, "route", "service", "30s", []string{"cursor.patch"},
		"[[patch_unit]]\nid = \"mark\"\nfiles = [\"out/vs/workbench/api/node/extensionHostProcess.js\"]\nneeds = \"reload\"\n")
	if _, err := pluginCall(n, Caller{}, "plugin.install", map[string]any{"dir": dir}); err != nil {
		t.Fatal(err)
	}
	keyBefore, err := os.ReadFile(cfg.BridgeKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	raw := finishRaw(t, n, Caller{}, "plugin.route.patch", map[string]any{"enabled": true})
	if !strings.Contains(raw, `"applied":true`) || !strings.Contains(raw, `"needs":"reload"`) {
		t.Fatalf("set on: %s", raw)
	}
	body, err := os.ReadFile(ext)
	if err != nil || !strings.Contains(string(body), "/* fake-unit */") {
		t.Fatalf("unit file: %s", body)
	}
	var product struct {
		Checksums map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal(mustRead(t, filepath.Join(app, "product.json")), &product); err != nil {
		t.Fatal(err)
	}
	if product.Checksums["vs/workbench/api/node/extensionHostProcess.js"] == "" {
		t.Fatal("checksum entry missing")
	}
	if keyAfter, err := os.ReadFile(cfg.BridgeKeyPath()); err != nil || string(keyAfter) != string(keyBefore) {
		t.Fatal("unit set rotated the bridge key")
	}
	status := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "route"})
	if !strings.Contains(status, `"unit":"mark"`) || !strings.Contains(status, `"applied":true`) {
		t.Fatalf("status: %s", status)
	}
	host := finishRaw(t, n, Caller{}, "plugin.route.patchstatus", map[string]any{})
	if !strings.Contains(host, `"cursor_version":"3.23.12"`) || !strings.Contains(host, `"applied":true`) {
		t.Fatalf("host status: %s", host)
	}

	raw = finishRaw(t, n, Caller{}, "plugin.route.patch", map[string]any{"enabled": false})
	if !strings.Contains(raw, `"applied":false`) || !strings.Contains(raw, `"needs":"reload"`) {
		t.Fatalf("set off: %s", raw)
	}
	if body, err = os.ReadFile(ext); err != nil || string(body) != string(original) {
		t.Fatalf("unit off left %q", body)
	}
	html := string(mustRead(t, filepath.Join(app, "out", "vs", "code", "electron-sandbox", "workbench", "workbench.html")))
	if !strings.Contains(html, "tether-bridge.js") {
		t.Fatal("turning a unit off removed the bridge")
	}

	// The flag is off. Turn it on, disable the plugin, and the file returns
	// to the original while the bridge stays.
	raw = finishRaw(t, n, Caller{}, "plugin.route.patch", map[string]any{"enabled": true})
	if !strings.Contains(raw, `"applied":true`) {
		t.Fatalf("set on again: %s", raw)
	}
	if _, err := pluginCall(n, Caller{}, "plugin.disable", map[string]any{"id": "route"}); err != nil {
		t.Fatal(err)
	}
	if body, err = os.ReadFile(ext); err != nil || string(body) != string(original) {
		t.Fatalf("disabled plugin left %q", body)
	}
	disabled := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "route"})
	if !strings.Contains(disabled, "plugin disabled") {
		t.Fatalf("disabled status: %s", disabled)
	}
	if _, err := pluginCall(n, Caller{}, "plugin.enable", map[string]any{"id": "route"}); err != nil {
		t.Fatal(err)
	}
	if body, err = os.ReadFile(ext); err != nil || !strings.Contains(string(body), "/* fake-unit */") {
		t.Fatalf("enable did not restore the unit: %q", body)
	}

	note := filepath.Join(cfg.PluginsDir(), "route", "note.txt")
	if err := os.WriteFile(note, []byte("changed"), 0o644); err != nil {
		t.Fatal(err)
	}
	tampered := mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": "route"})
	if !strings.Contains(tampered, "tampered") || !strings.Contains(tampered, "plugin tampered") {
		t.Fatalf("tampered status: %s", tampered)
	}
	if body, err = os.ReadFile(ext); err != nil || string(body) != string(original) {
		t.Fatalf("tampered plugin left %q", body)
	}
}

func TestPluginGuardedBundle(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS fixture")
	}
	var app string
	n, _ := startBridgeNodeLogs(t, func(cfg *config.Node) { cfg.Cursor.PatchBridge = true; _, app = featureBundle(t, cfg) })
	n.SetCursor(&fakeCursor{running: true, pid: 42})
	script := &signScript{matches: 1}
	n.setFeatureHooks(&featureHooks{goos: "darwin", run: script.Run, catalog: func(string) []adapters.Feature {
		f := moltenFeature()
		f.Name = "molten-shortcode"
		return []adapters.Feature{f}
	}})
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	bin := buildFakePlugin(t)
	const unit = `[[patch_unit]]
id="mark"
files=["out/vs/workbench/api/node/extensionHostProcess.js"]
needs="reload"
`
	install := func(id, extra string) {
		dir := stageFake(t, bin, id, "service", "30s", []string{"cursor.patch"}, extra)
		mustRaw(t, n, Caller{}, "plugin.install", map[string]any{"dir": dir})
		waitFor(t, underLoad, func() bool {
			return strings.Contains(mustRaw(t, n, Caller{}, "plugin.status", map[string]any{"id": id}), `"status":"running"`)
		})
	}
	install("bundle", unit)
	path := filepath.Join(app, "out/vs/workbench/api/node/extensionHostProcess.js")
	original := string(mustRead(t, path))
	set := func(on bool) plugin.PatchSetResult {
		res, err := n.plugins.PatchSet(n.ctx, "bundle", "mark", on)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	if r := set(true); r.Enabled || r.Applied || r.Reason == "" || string(mustRead(t, path)) != original {
		t.Fatalf("missing identity wrote: %+v", r)
	}
	saveIdentity(t, n, fixtureIdentity, nil)
	script.failVerify = true
	if r := set(true); r.Enabled || r.Applied || string(mustRead(t, path)) != original {
		t.Fatalf("failed verify did not roll back: %+v", r)
	}
	script.failVerify = false
	if r := set(true); !r.Applied || !strings.Contains(string(mustRead(t, path)), "fake-unit") {
		t.Fatalf("valid unit: %+v", r)
	}
	signed := len(script.signPaths())
	saveIdentity(t, n, fixtureIdentity, nil) // simulate a legacy unit without Resigned
	if r := set(false); r.Applied || string(mustRead(t, path)) != original || len(script.signPaths()) <= signed {
		t.Fatalf("unsigned removal: %+v", r)
	}
	const caps = "[requires]\ncapabilities=[\"cursor.model.shortcode\"]\n"
	install("borrow", unit+caps)
	waitFor(t, underLoad, func() bool { return strings.Contains(engineNow(t, app), "fixture") })
	n.patchMu.Lock()
	n.patchMu.Unlock()
	f, err := n.loadPatchFile()
	if err != nil || len(f.Features) != 0 || len(restartNames(n.effectiveView(f))) != 1 {
		t.Fatalf("manual vs borrowed: %+v %v", f, err)
	}
	sum, gone, ok := n.bridgeKeySum()
	if !ok || gone {
		t.Fatal("missing fixture bridge")
	}
	n.noteRestarted(restartNames(n.effectiveView(f)), sum)
	lk, err := n.lockAndRecover(n.ctx)
	if err != nil {
		t.Fatal(err)
	}
	n.settleRestarted()
	lk.Release()
	f, err = n.loadPatchFile()
	if err != nil || len(f.Features) != 0 || f.Status["molten-shortcode"] != adapters.FeatureApplied {
		t.Fatal("restart did not settle shared feature", err)
	}
	offline, err := plugin.LoadPatchPlan(n.cfg)
	if err != nil || len(offline.Features) != 1 || offline.Features[0] != "molten-shortcode" {
		t.Fatalf("offline %+v %v", offline, err)
	}
	install("second", caps)
	mustRaw(t, n, Caller{}, "plugin.disable", map[string]any{"id": "borrow"})
	if !strings.Contains(engineNow(t, app), "fixture") {
		t.Fatal("removed a shared dependency too early")
	}
	mustRaw(t, n, Caller{}, "plugin.disable", map[string]any{"id": "second"})
	waitFor(t, underLoad, func() bool { return engineNow(t, app) == string(featureEngineBody()) })
	assertNoAdHoc(t, script)
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
