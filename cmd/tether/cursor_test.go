package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
)

// fakeApp copies the adapter's synthetic install; tests never touch a real one.
func fakeApp(t *testing.T) string {
	t.Helper()
	src := filepath.Join("..", "..", "internal", "cursor", "adapters", "v3_23_12", "testdata", "install")
	dst := t.TempDir()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, raw, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dst, "resources", "app")
}

func hashTree(t *testing.T, dir string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(p)
			out[p] = sha256.Sum256(raw)
		}
		return nil
	})
	return out
}

func cursorCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(append([]string{"cursor"}, args...), strings.NewReader(""), &stdout, &stderr)
	return code, stdout.String(), stderr.String()
}

func TestPatchFeaturesDefaultOff(t *testing.T) {
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7431")
	code, out, errOut := cursorCmd(t, "patch", "feature", "list", "--config", cfgPath)
	if code != 0 {
		t.Fatalf("list: %d %s %s", code, out, errOut)
	}
	for _, name := range append([]string{adapters.Extension}, adapters.PublicFeatureNames()...) {
		if !strings.Contains(out, name+" off\n") {
			t.Fatalf("list: %s", out)
		}
	}
	if strings.Contains(out, "Fixture Sign Identity") || strings.Contains(out, "sign_identity") {
		t.Fatal("list echoed an identity")
	}
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.CursorPatchPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CursorPatchPath(), []byte("{\n  \"features\": [],\n  \"sign_identity\": \"Fixture Sign Identity\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = cursorCmd(t, "patch", "feature", "list", "--config", cfgPath)
	if code != 0 || strings.Contains(out, "Fixture Sign Identity") {
		t.Fatalf("list with an identity: %d %s %s", code, out, errOut)
	}
}

func TestFeatureListUnreadableIsNotAllOff(t *testing.T) {
	var buf bytes.Buffer
	writeFeatureLines(&buf, nil, nil, "unreadable", false, false)
	out := buf.String()
	if strings.Contains(out, " off") {
		t.Fatalf("unreadable list painted off: %s", out)
	}
	for _, name := range append([]string{adapters.Extension}, adapters.PublicFeatureNames()...) {
		if !strings.Contains(out, name+" unreadable") {
			t.Fatalf("list: %s", out)
		}
	}
	if !strings.Contains(out, "signature: unreadable") {
		t.Fatalf("list: %s", out)
	}
}

func TestVerifyReportsUnreadablePatchFile(t *testing.T) {
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7438")
	app := fakeApp(t)
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(cfg.CursorPatchPath()), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.CursorPatchPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, out, errOut := cursorCmd(t, "patch", "verify", "--config", cfgPath, "--app", app)
	if strings.Contains(out, "molten-login off") || strings.Contains(out, "token-deliver off") {
		t.Fatalf("verify listed features as off: %s", out)
	}
	if !strings.Contains(out, "cursor-patch.json:") {
		t.Fatalf("verify: %s %s", out, errOut)
	}
	if strings.Contains(out+errOut, "Fixture Sign Identity") {
		t.Fatal("verify echoed an identity")
	}
	_, out, errOut = cursorCmd(t, "patch", "verify", "--json", "--config", cfgPath, "--app", app)
	if strings.Contains(out, "patch_features") || strings.Contains(out, "molten-login") {
		t.Fatalf("json verify listed features: %s", out)
	}
	if !strings.Contains(out, "patch_file") {
		t.Fatalf("json verify: %s %s", out, errOut)
	}
}

func TestCursorPatchLifecycle(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7431")
	app := fakeApp(t)
	before := hashTree(t, app)

	code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app)
	if code != 0 || !strings.Contains(out, "patched") {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	stateDir := filepath.Join(filepath.Dir(cfgPath), "config") // bridge.key sits in the config dir
	keyRaw, err := os.ReadFile(filepath.Join(stateDir, "bridge.key"))
	if err != nil || len(strings.TrimSpace(string(keyRaw))) != 64 {
		t.Fatalf("bridge.key: %q %v", keyRaw, err)
	}
	script, _ := os.ReadFile(filepath.Join(app, "out", "vs", "code", "electron-sandbox", "workbench", "tether-bridge.js"))
	if !strings.Contains(string(script), `"ws://127.0.0.1:7431/bridge"`) || !strings.Contains(string(script), strings.TrimSpace(string(keyRaw))) {
		t.Fatal("script does not carry the node address and the rotated key")
	}
	if strings.Contains(out+errOut, strings.TrimSpace(string(keyRaw))) {
		t.Fatal("the bridge key must never be printed")
	}

	code, out, _ = cursorCmd(t, "patch", "verify", "--config", cfgPath, "--app", app, "--json")
	var rep struct {
		Patched  bool     `json:"patched"`
		Problems []string `json:"problems"`
	}
	if err := json.Unmarshal([]byte(out), &rep); err != nil || code != 0 || !rep.Patched || len(rep.Problems) != 0 {
		t.Fatalf("verify: %d %s", code, out)
	}

	code, out, errOut = cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app)
	if code != 0 {
		t.Fatalf("revert: %d %s %s", code, out, errOut)
	}
	after := hashTree(t, app)
	if len(after) != len(before) {
		t.Fatal("file set changed after revert")
	}
	for p, sum := range before {
		if after[p] != sum {
			t.Fatalf("%s differs after revert", p)
		}
	}
	if _, err := os.Stat(filepath.Join(stateDir, "bridge.key")); err == nil {
		t.Fatal("bridge.key should go with the patch")
	}
	if code, _, _ := cursorCmd(t, "patch", "verify", "--config", cfgPath, "--app", app); code == 0 {
		t.Fatal("verify must fail on an unpatched install")
	}
}

func TestCursorPatchRefusesUnknownVersion(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7432")
	app := fakeApp(t)
	pj := filepath.Join(app, "product.json")
	raw, _ := os.ReadFile(pj)
	if err := os.WriteFile(pj, bytes.Replace(raw, []byte(`"version": "3.23.12"`), []byte(`"version": "3.30.0"`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	before := hashTree(t, app)
	code, _, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app)
	if code == 0 || !strings.Contains(errOut, "3.30.0") {
		t.Fatalf("apply on 3.30.0: %d %s", code, errOut)
	}
	for p, sum := range hashTree(t, app) {
		if before[p] != sum {
			t.Fatalf("%s touched", p)
		}
	}
	code, out, _ := cursorCmd(t, "verify", "--config", cfgPath, "--app", app)
	if code == 0 || !strings.Contains(out, "hooks") {
		t.Fatalf("cursor verify must report the degraded mode: %d %s", code, out)
	}
}

// The node.toml tether init writes leaves Cursor's debug port off and says
// why next to the commented-out line.
func TestConfigSkeletonLeavesTheDebugPortOff(t *testing.T) {
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte(configSkeleton), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Cursor.DebugPort != 0 {
		t.Fatalf("the skeleton sets debug_port %d", cfg.Cursor.DebugPort)
	}
	if !strings.Contains(configSkeleton, "\n# debug_port = ") || !strings.Contains(configSkeleton, "any local process can drive Cursor") {
		t.Fatalf("the skeleton must show debug_port commented out, with the warning:\n%s", configSkeleton)
	}
}

// tether cursor verify lists Cursor's DevTools targets only when a debug
// port is configured; without one that line is simply absent.
func TestCursorVerifyWithoutADebugPort(t *testing.T) {
	devtools := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/json/list" {
			_, _ = w.Write([]byte(`[{},{}]`))
		}
	}))
	defer devtools.Close()
	cfgPath, _ := writeTestConfig(t, freeAddr(t))
	app := fakeApp(t)
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	runtime := func() map[string]any {
		t.Helper()
		code, out, errOut := cursorCmd(t, "verify", "--config", cfgPath, "--app", app, "--json")
		var rep struct {
			Runtime map[string]any `json:"runtime"`
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil || code != 0 {
			t.Fatalf("verify: %d %s %s", code, out, errOut)
		}
		return rep.Runtime
	}
	if rt := runtime(); rt["patch_ok"] != true || rt["devtools_targets"] != nil || rt["warning"] != nil {
		t.Fatalf("debug_port 0: %v", rt)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	port := devtools.Listener.Addr().(*net.TCPAddr).Port
	if err := os.WriteFile(cfgPath, bytes.Replace(raw, []byte("debug_port = 0"), []byte(fmt.Sprintf("debug_port = %d", port)), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	// a node.toml written before the port was off by default still sets it:
	// verify says what that means
	if rt := runtime(); rt["devtools_targets"] != float64(2) || rt["warning"] != config.DebugPortWarning {
		t.Fatalf("debug_port %d: %v", port, rt)
	}
	if _, out, _ := cursorCmd(t, "verify", "--config", cfgPath, "--app", app); !strings.Contains(out, "warning: "+config.DebugPortWarning) {
		t.Fatalf("verify without --json:\n%s", out)
	}
}

func TestPrintReportShowsWarningsWithoutFailing(t *testing.T) {
	rep := adapters.Report{Version: "3.23.12", Patched: true, Warnings: []string{"other accounts may read the bridge key"}}
	var out bytes.Buffer
	printReport(&out, rep, false)
	if !strings.Contains(out.String(), "  warning: other accounts may read the bridge key\n") || exitFor(rep) != 0 {
		t.Fatalf("%q, exit %d", out.String(), exitFor(rep))
	}
}

func TestCursorUsage(t *testing.T) {
	if code, _, _ := cursorCmd(t); code != 2 {
		t.Fatal("bare tether cursor is a usage error")
	}
	if code, _, _ := cursorCmd(t, "patch", "explode"); code != 2 {
		t.Fatal("unknown patch verb is a usage error")
	}
}

// After Cursor updated itself in place (new version, new workbench.html),
// revert finds the 3.23.12 backup, removes the bridge script and the key,
// and leaves Cursor's own files alone.
func TestCursorRevertAfterCursorUpdatedItself(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7433")
	app := fakeApp(t)
	htmlPath := filepath.Join(app, "out", "vs", "code", "electron-sandbox", "workbench", "workbench.html")
	original, err := os.ReadFile(htmlPath)
	if err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	// the update: product.json says 3.24.0 and workbench.html is the update's own
	pj := filepath.Join(app, "product.json")
	raw, err := os.ReadFile(pj)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(raw), `"version": "3.23.12"`, `"version": "3.24.0"`, 1)
	if updated == string(raw) {
		t.Fatal("test install has no 3.23.12 version line")
	}
	if err := os.WriteFile(pj, []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(htmlPath, original, 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app)
	if code != 0 || !strings.Contains(out, "nothing needed restoring") {
		t.Fatalf("revert after the update: %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(filepath.Join(app, "out", "vs", "code", "electron-sandbox", "workbench", "tether-bridge.js")); err == nil {
		t.Fatal("the bridge script must be removed")
	}
	cfgDir := filepath.Join(filepath.Dir(cfgPath), "config")
	if _, err := os.Stat(filepath.Join(cfgDir, "bridge.key")); err == nil {
		t.Fatal("bridge.key must go with the patch")
	}
	if got, _ := os.ReadFile(pj); string(got) != updated {
		t.Fatal("revert wrote the update's product.json")
	}
	if got, _ := os.ReadFile(htmlPath); string(got) != string(original) {
		t.Fatal("revert wrote the update's workbench.html")
	}
	code, _, errOut = cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app)
	if code == 0 || !strings.Contains(errOut, "no tether patch backup") {
		t.Fatalf("second revert: %d %s", code, errOut)
	}
}

// revert pointed at another install is refused and keeps bridge.key, so the
// patched install can still be reverted afterwards.
func TestCursorRevertOfAnotherInstallKeepsTheKey(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7434")
	app, other := fakeApp(t), fakeApp(t)
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	keyPath := filepath.Join(filepath.Dir(cfgPath), "config", "bridge.key")
	code, _, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", other)
	if code == 0 || !strings.Contains(errOut, "belongs to the install at") {
		t.Fatalf("revert of another install: %d %s", code, errOut)
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatalf("bridge.key must stay after a refused revert: %v", err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("revert of the patched install: %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatal("bridge.key goes with a successful revert")
	}
}

const cliIdentity = "Fixture Sign Identity"
const cliMark = "/*fixture*/\n"
const cliEngineRel = "molten/dist/engine/engine.cjs"

func TestPatchApplyKeepsEnabledFeature(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7436")
	body := []byte("engine-v1\n")
	engine := filepath.Join(app, filepath.FromSlash(cliEngineRel))
	if err := os.MkdirAll(filepath.Dir(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	script := &cliSign{}
	signCommand = script.run
	testFeatures = func(string) []adapters.Feature {
		return []adapters.Feature{cliFeature(hex.EncodeToString(sum[:]))}
	}
	t.Cleanup(func() {
		signCommand = nil
		testFeatures = nil
	})
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{Extension: true, SignIdentity: cliIdentity}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := cursorCmd(t, "patch", "feature", "on", "molten-login", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("feature on: %d %s %s", code, out, errOut)
	}
	if strings.Count(readFile(t, engine), cliMark) != 1 {
		t.Fatalf("feature bytes %q", readFile(t, engine))
	}
	if !sawSign(script.signed, cliIdentity) {
		t.Fatal("feature on did not sign with the configured identity")
	}
	signed := len(script.signed)
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply again: %d %s %s", code, out, errOut)
	}
	if strings.Count(readFile(t, engine), cliMark) != 1 {
		t.Fatalf("feature bytes after apply %q", readFile(t, engine))
	}
	if len(script.signed) <= signed || !sawSign(script.signed[signed:], cliIdentity) {
		t.Fatal("patch apply did not resign with the configured identity")
	}
}

func TestRevertClearsFeatureSwitch(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7437")
	script := &cliSign{}
	signCommand = script.run
	t.Cleanup(func() { signCommand = nil })
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{
		Features:     []string{"molten-login"},
		SignIdentity: cliIdentity,
		Resigned:     true,
		AutoVersion:  "3.32.24",
		AutoAttempt:  "3.32.24",
		AutoWait:     "held",
		Status:       map[string]string{"molten-login": "pending-restart"},
	}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("revert: %d %s %s", code, out, errOut)
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Features) != 0 || len(f.Status) != 0 || !f.Resigned || f.SignIdentity != cliIdentity || f.AutoVersion != "" || f.AutoAttempt != "" || f.AutoWait != "" {
		t.Fatalf("switch %+v", f)
	}
	if !sawSign(script.signed, cliIdentity) {
		t.Fatal("revert did not sign with the configured identity")
	}
	code, listOut, errOut := cursorCmd(t, "patch", "feature", "list", "--config", cfgPath, "--app", app)
	if code != 0 {
		t.Fatalf("list: %d %s", code, errOut)
	}
	_, verifyOut, errOut := cursorCmd(t, "patch", "verify", "--config", cfgPath, "--app", app)
	if !strings.Contains(listOut, "molten-login off") || !strings.Contains(listOut, "signature: configured") {
		t.Fatalf("list: %s", listOut)
	}
	if !strings.Contains(verifyOut, "signature: configured") || !strings.Contains(listOut, "official: false") || !strings.Contains(verifyOut, "official: false") {
		t.Fatalf("verify: %s", verifyOut)
	}
	if strings.Contains(listOut+verifyOut, cliIdentity) {
		t.Fatal("signature report echoed the identity")
	}
}

// A revert whose signature fails puts back the patch backup, bridge.key and
// the switch with the bundle, so verify still passes and the next revert
// still has its backup.
func TestRevertSignFailureKeepsBackup(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7437")
	script := &cliSign{}
	signCommand = script.run
	t.Cleanup(func() { signCommand = nil })
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	switchOn := patchfile.File{Features: []string{"molten-login"}, SignIdentity: cliIdentity, Resigned: true}
	if err := patchfile.Save(cfg.CursorPatchPath(), switchOn); err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(cfg.PatchBackupDir(), "3.32.24", "manifest.json")
	manifestBefore := readFile(t, manifest)
	keyBefore := readFile(t, cfg.BridgeKeyPath())
	bridge := filepath.Join(app, filepath.FromSlash(adapters.BridgeScript))
	scriptBefore := readFile(t, bridge)

	script.failVerify = true
	if code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app); code == 0 {
		t.Fatalf("revert with a failing signature: %s %s", out, errOut)
	}
	if readFile(t, manifest) != manifestBefore || readFile(t, cfg.BridgeKeyPath()) != keyBefore || readFile(t, bridge) != scriptBefore {
		t.Fatal("failed revert did not put the backup, key and bridge back")
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil || !f.Has("molten-login") || !f.Resigned {
		t.Fatalf("switch after a failed revert: %+v %v", f, err)
	}
	script.failVerify = false
	if code, out, errOut := cursorCmd(t, "patch", "verify", "--config", cfgPath, "--app", app); code != 0 || strings.Contains(out, "changed") {
		t.Fatalf("verify after a failed revert: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("revert after a failed revert: %d %s %s", code, out, errOut)
	}
	if _, err := os.Stat(manifest); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("backup after revert: %v", err)
	}
	if _, err := os.Stat(bridge); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("bridge script after revert: %v", err)
	}
}

// A revert that stops after its Commit and before the committed marker has
// already removed bridge.key; the next Recover puts the key back with the
// bundle, the backup and the switch, and the next revert finishes.
func TestRevertCrashBeforeMarkRollsBackKeyWithBundle(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7438")
	script := &cliSign{}
	signCommand = script.run
	t.Cleanup(func() {
		signCommand = nil
		revertCommitted = nil
	})
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{Features: []string{"molten-login"}, SignIdentity: cliIdentity, Resigned: true}); err != nil {
		t.Fatal(err)
	}
	bundle, ok := featureop.Bundle(app)
	if !ok {
		t.Fatal("no bundle")
	}
	manifest := filepath.Join(cfg.PatchBackupDir(), "3.32.24", "manifest.json")
	bridge := filepath.Join(app, filepath.FromSlash(adapters.BridgeScript))
	before := map[string]string{}
	for _, p := range []string{manifest, cfg.BridgeKeyPath(), bridge, cfg.CursorPatchPath()} {
		before[p] = readFile(t, p)
	}

	revertCommitted = func() {
		if _, err := os.Stat(cfg.BridgeKeyPath()); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("bridge.key still there at the end of Commit: %v", err)
		}
		panic("crash before the committed marker")
	}
	func() {
		defer func() { _ = recover() }()
		cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app)
	}()
	revertCommitted = nil
	if _, err := os.Stat(cfg.BridgeKeyPath()); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("bridge.key after the crash: %v", err)
	}
	if err := featureop.Recover(bundle, cfg.Paths.State, guardSides(cfg)...); err != nil {
		t.Fatal(err)
	}
	for p, want := range before {
		if got := readFile(t, p); got != want {
			t.Fatalf("%s not rolled back", filepath.Base(p))
		}
	}
	if code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("revert after recover: %d %s %s", code, out, errOut)
	}
	for _, p := range []string{cfg.BridgeKeyPath(), manifest, bridge} {
		if _, err := os.Stat(p); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s after revert: %v", filepath.Base(p), err)
		}
	}
}

// A snapshot beside the bundle whose side list names a path this install
// does not keep does not stop a revert. It is left in place and named by
// its absolute path.
func TestRevertGoesOnPastUnknownSnapshot(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7440")
	script := &cliSign{}
	signCommand = script.run
	t.Cleanup(func() { signCommand = nil })
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{Features: []string{"molten-login"}, SignIdentity: cliIdentity, Resigned: true}); err != nil {
		t.Fatal(err)
	}
	bundle, _ := featureop.Bundle(app)
	if _, err := featureop.Take(bundle, cfg.Paths.State, guardSides(cfg)...); err != nil {
		t.Fatal(err)
	}
	snaps, _ := filepath.Glob(filepath.Join(filepath.Dir(bundle), ".tether-bundle-snap-*"))
	if len(snaps) != 1 {
		t.Fatalf("snapshots %v", snaps)
	}
	planted := `[{"path":"` + filepath.Join(t.TempDir(), "planted") + `","absent":true}]`
	if err := os.WriteFile(filepath.Join(snaps[0], "tether-snap-sides"), []byte(planted), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := cursorCmd(t, "patch", "revert", "--config", cfgPath, "--app", app)
	if code != 0 {
		t.Fatalf("revert refused past an unknown snapshot: %d %s %s", code, out, errOut)
	}
	if !strings.Contains(errOut, "warning") || !strings.Contains(errOut, snaps[0]) {
		t.Fatalf("warning does not name %s: %s", snaps[0], errOut)
	}
	if _, err := os.Lstat(snaps[0]); err != nil {
		t.Fatalf("unknown snapshot removed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(app, filepath.FromSlash(adapters.BridgeScript))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("bridge script after revert: %v", err)
	}
}

// A write stopped after its Commit and before the committed marker left the
// switch on and the engine patched, with a snapshot that has both off.
// apply restores before it reads the switch, so both end off.
func TestApplyRestoresSnapshotBeforeReadingSwitch(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7441")
	body := []byte("engine-v1\n")
	engine := filepath.Join(app, filepath.FromSlash(cliEngineRel))
	if err := os.MkdirAll(filepath.Dir(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	script := &cliSign{}
	signCommand = script.run
	testFeatures = func(string) []adapters.Feature {
		return []adapters.Feature{cliFeature(hex.EncodeToString(sum[:]))}
	}
	t.Cleanup(func() {
		signCommand = nil
		testFeatures = nil
	})
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{SignIdentity: cliIdentity}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	bundle, _ := featureop.Bundle(app)
	if _, err := featureop.Take(bundle, cfg.Paths.State, guardSides(cfg)...); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, append(append([]byte{}, body...), cliMark...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{
		Features: []string{"molten-login"}, SignIdentity: cliIdentity, Resigned: true,
		Status: map[string]string{"molten-login": "pending-restart"},
	}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply after the crash: %d %s %s", code, out, errOut)
	}
	if readFile(t, engine) != string(body) {
		t.Fatalf("engine %q, switch is off", readFile(t, engine))
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil || len(f.Features) != 0 || f.Resigned {
		t.Fatalf("switch %+v %v", f, err)
	}
	if snaps, _ := filepath.Glob(filepath.Join(filepath.Dir(bundle), ".tether-bundle-snap-*")); len(snaps) != 0 {
		t.Fatalf("snapshots left: %v", snaps)
	}
}

// feature off waits for the install lock before it reads cursor-patch.json:
// what another writer saved while it waited is kept.
func TestFeatureOffReadsSwitchUnderInstallLock(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app := resigningApp(t, "127.0.0.1:7439")
	body := []byte("engine-v1\n")
	engine := filepath.Join(app, filepath.FromSlash(cliEngineRel))
	if err := os.MkdirAll(filepath.Dir(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	script := &cliSign{}
	signCommand = script.run
	testFeatures = func(string) []adapters.Feature {
		return []adapters.Feature{cliFeature(hex.EncodeToString(sum[:]))}
	}
	t.Cleanup(func() {
		signCommand = nil
		testFeatures = nil
	})
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{SignIdentity: cliIdentity}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	if code, out, errOut := cursorCmd(t, "patch", "feature", "on", "molten-login", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("on: %d %s %s", code, out, errOut)
	}
	lk, err := featureop.LockInstall(context.Background(), app, cfg.Paths.State)
	if err != nil {
		t.Fatal(err)
	}
	type result struct {
		code     int
		out, err string
	}
	done := make(chan result, 1)
	go func() {
		code, out, errOut := cursorCmd(t, "patch", "feature", "off", "molten-login", "--config", cfgPath, "--app", app)
		done <- result{code, out, errOut}
	}()
	time.Sleep(300 * time.Millisecond)
	select {
	case r := <-done:
		lk.Release()
		t.Fatalf("feature off ran under another holder's lock: %+v", r)
	default:
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	f.AutoVersion = "3.32.24"
	if err := patchfile.Save(cfg.CursorPatchPath(), f); err != nil {
		t.Fatal(err)
	}
	lk.Release()
	r := <-done
	if r.code != 0 {
		t.Fatalf("off: %+v", r)
	}
	f, err = patchfile.Load(cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	if f.Has("molten-login") || f.AutoVersion != "3.32.24" {
		t.Fatalf("switch %+v", f)
	}
	if strings.Contains(readFile(t, engine), cliMark) {
		t.Fatal("feature still in the engine")
	}
}

func resigningApp(t *testing.T, local string) (cfgPath, app string) {
	t.Helper()
	cfgPath, _ = writeTestConfig(t, local)
	bundle := filepath.Join(t.TempDir(), "Fixture.app")
	app = filepath.Join(bundle, "Contents", "Resources", "app")
	src := filepath.Join("..", "..", "internal", "cursor", "adapters", "v3_32_24", "testdata", "install", "resources", "app")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(app, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, raw, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{
		"Contents/Frameworks/Electron Framework.framework/Versions/A/Libraries/libfixture.dylib",
		"Contents/Frameworks/Electron Framework.framework/Versions/A/Helpers/chrome_crashpad_handler",
		"Contents/Frameworks/Squirrel.framework/Versions/A/Resources/ShipIt",
	} {
		p := filepath.Join(bundle, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		payload := []byte("m")
		if strings.HasSuffix(p, ".dylib") {
			payload = append([]byte{0xCF, 0xFA, 0xED, 0xFE}, payload...)
		}
		if err := os.WriteFile(p, payload, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, rel := range []string{
		"Contents/Frameworks/Electron Framework.framework",
		"Contents/Frameworks/Mantle.framework",
		"Contents/Frameworks/ReactiveObjC.framework",
		"Contents/Frameworks/Squirrel.framework",
		"Contents/Frameworks/Cursor Helper.app",
		"Contents/Frameworks/Cursor Helper (GPU).app",
		"Contents/Frameworks/Cursor Helper (Plugin).app",
		"Contents/Frameworks/Cursor Helper (Renderer).app",
	} {
		if err := os.MkdirAll(filepath.Join(bundle, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return cfgPath, app
}

func cliFeature(sum string) adapters.Feature {
	return adapters.Feature{
		Name:  "molten-login",
		Files: []string{cliEngineRel},
		Builds: map[string]map[string]string{
			"3.32.24": {cliEngineRel: sum},
			"3.32.25": {cliEngineRel: sum},
		},
		Anchor: func(string, []byte) int { return 1 },
		Transform: func(_ string, original []byte) ([]byte, error) {
			return append(append([]byte{}, original...), []byte(cliMark)...), nil
		},
	}
}

type cliSign struct {
	signed     [][]string
	failVerify bool
}

func (s *cliSign) run(_ context.Context, name string, args []string) ([]byte, error) {
	for i, a := range args {
		if (a == "--sign" || a == "-s") && i+1 < len(args) && (args[i+1] == "-" || args[i+1] == "") {
			return nil, fmt.Errorf("ad-hoc sign")
		}
	}
	if strings.HasSuffix(name, "security") {
		return []byte("  1) AAAA \"Fixture Sign Identity\"\n"), nil
	}
	if sawArg(args, "--sign") {
		s.signed = append(s.signed, append([]string{}, args...))
		return []byte("signed\n"), nil
	}
	if sawArg(args, "--verify") && s.failVerify {
		return []byte("invalid signature\n"), fmt.Errorf("exit status 1")
	}
	if sawArg(args, "--xml") {
		return []byte(`<?xml version="1.0" encoding="UTF-8"?><plist version="1.0"><dict></dict></plist>`), nil
	}
	return []byte("Identifier=fixture\nCodeDirectory v=1 flags=0x10000(runtime)\nAuthority=Fixture Sign Identity\n"), nil
}

func sawSign(calls [][]string, id string) bool {
	for _, args := range calls {
		for i, a := range args {
			if a == "--sign" && i+1 < len(args) && args[i+1] == id {
				return true
			}
		}
	}
	return false
}

func sawArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}
