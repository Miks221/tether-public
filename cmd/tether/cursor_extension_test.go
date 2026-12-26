package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
)

const (
	cliHostRel = "molten/dist/host/fixture-host.cjs"
	cliHostNew = "molten/dist/host/tether-fixture.cjs"
	cliTokenMk = "/*deliver*/\n"
)

// extensionApp is a resigning fixture with molten-login on the engine and
// token-deliver on a host file plus one new file, the bridge applied and
// cursor-patch.json saved with the given switch.
func extensionApp(t *testing.T, local string, ext bool) (cfgPath, app string, script *cliSign) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app = resigningApp(t, local)
	sums := map[string]string{}
	for rel, body := range map[string]string{cliEngineRel: "engine-v1\n", cliHostRel: "host-v1\n"} {
		p := filepath.Join(app, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256([]byte(body))
		sums[rel] = hex.EncodeToString(sum[:])
	}
	deliver := adapters.Feature{
		Name:     "token-deliver",
		Files:    []string{cliHostRel},
		NewFiles: []adapters.NewFile{{Rel: cliHostNew, Mode: 0o600}},
		Builds:   map[string]map[string]string{"3.32.24": {cliHostRel: sums[cliHostRel]}},
		Anchor:   func(string, []byte) int { return 1 },
		Transform: func(rel string, original []byte) ([]byte, error) {
			if rel == cliHostNew {
				return []byte("deliver-script\n"), nil
			}
			return append(append([]byte{}, original...), []byte(cliTokenMk)...), nil
		},
	}
	script = &cliSign{}
	signCommand = script.run
	testFeatures = func(string) []adapters.Feature {
		return []adapters.Feature{cliFeature(sums[cliEngineRel]), deliver}
	}
	t.Cleanup(func() {
		signCommand = nil
		testFeatures = nil
	})
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{Extension: ext, SignIdentity: cliIdentity}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	return cfgPath, app, script
}

func mustCursor(t *testing.T, args ...string) string {
	t.Helper()
	code, out, errOut := cursorCmd(t, args...)
	if code != 0 {
		t.Fatalf("%v: %d %s %s", args, code, out, errOut)
	}
	return out
}

func appFile(t *testing.T, app, rel string) (string, bool) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(app, filepath.FromSlash(rel)))
	if os.IsNotExist(err) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(raw), true
}

func patchState(t *testing.T, cfgPath string) patchfile.File {
	t.Helper()
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func TestCLIPatchExtension(t *testing.T) {
	cfgPath, app, script := extensionApp(t, "127.0.0.1:7461", false)
	at := []string{"--config", cfgPath, "--app", app}
	signed := len(script.signed)
	out := mustCursor(t, append([]string{"patch", "feature", "on", "molten-login"}, at...)...)
	if !strings.Contains(out, "molten-login held\n") || !strings.Contains(out, heldHint) || strings.Contains(out, "restart Cursor") {
		t.Fatalf("tick under an off switch: %s", out)
	}
	if body, _ := appFile(t, app, cliEngineRel); body != "engine-v1\n" || len(script.signed) != signed {
		t.Fatalf("tick under an off switch rebuilt: %q", body)
	}
	if f := patchState(t, cfgPath); f.Extension || !f.Has("molten-login") {
		t.Fatalf("tick not recorded: %+v", f)
	}
	out = mustCursor(t, append([]string{"patch", "feature", "list"}, at...)...)
	if !strings.Contains(out, "extension off\n") || !strings.Contains(out, "molten-login held\n") || !strings.Contains(out, "molten-model-chip off\n") {
		t.Fatalf("list: %s", out)
	}
	out = mustCursor(t, append([]string{"patch", "extension", "on"}, at...)...)
	if !strings.Contains(out, "extension on\n") || !strings.Contains(out, "restart Cursor to load it") {
		t.Fatalf("switch on: %s", out)
	}
	if body, _ := appFile(t, app, cliEngineRel); strings.Count(body, cliMark) != 1 || !sawSign(script.signed, cliIdentity) {
		t.Fatalf("switch on did not write the tick: %q", body)
	}
	out = mustCursor(t, append([]string{"patch", "feature", "list"}, at...)...)
	if !strings.Contains(out, "extension on\n") || !strings.Contains(out, "molten-login "+adapters.FeaturePendingRestart+"\n") {
		t.Fatalf("list: %s", out)
	}
	for _, bad := range [][]string{{"patch", "extension"}, {"patch", "extension", "maybe"}, {"patch", "extension", "on", "molten-login"}} {
		if code, _, _ := cursorCmd(t, append(bad, at...)...); code != 2 {
			t.Fatalf("%v: exit %d", bad, code)
		}
	}
	code, _, errOut := cursorCmd(t, append([]string{"patch", "feature", "on", adapters.Extension}, at...)...)
	if code != 2 || !strings.Contains(errOut, adapters.PublicFeatureError()) {
		t.Fatalf("feature on extension: %d %s", code, errOut)
	}
	for _, name := range adapters.PublicFeatureNames() {
		if !strings.Contains(errOut, name) {
			t.Fatalf("error text misses %s: %s", name, errOut)
		}
	}
}

func TestCLIPatchExtensionRemoteWords(t *testing.T) {
	var buf bytes.Buffer
	printFeatureResult(&buf, "list", []byte(`{"patch_features":{"molten-login":"held","molten-model-chip":"needs-molten-shortcode"},"patch_extension":false,"resign":"ready"}`))
	out := buf.String()
	for _, want := range []string{"extension off\n", "molten-login held\n", "token-deliver off\n", "molten-shortcode off\n", "molten-model-chip needs-molten-shortcode\n"} {
		if !strings.Contains(out, want) {
			t.Fatalf("list misses %q: %s", want, out)
		}
	}
	buf.Reset()
	printFeatureResult(&buf, "on", []byte(`{"name":"token-deliver","status":"held","restarted":false}`))
	if buf.String() != "token-deliver held\n"+heldHint+"\n" {
		t.Fatalf("held answer: %q", buf.String())
	}
	buf.Reset()
	printFeatureResult(&buf, "on", []byte(`{"name":"extension","status":"on","restarted":false}`))
	if !strings.HasPrefix(buf.String(), "extension on\n") {
		t.Fatalf("switch answer: %q", buf.String())
	}
}

func TestExtensionOffRestores(t *testing.T) {
	cfgPath, app, _ := extensionApp(t, "127.0.0.1:7462", true)
	at := []string{"--config", cfgPath, "--app", app}
	mustCursor(t, append([]string{"patch", "feature", "on", "molten-login"}, at...)...)
	mustCursor(t, append([]string{"patch", "feature", "on", "token-deliver"}, at...)...)
	written := func(want bool) {
		t.Helper()
		engine, _ := appFile(t, app, cliEngineRel)
		host, _ := appFile(t, app, cliHostRel)
		_, created := appFile(t, app, cliHostNew)
		if want {
			if strings.Count(engine, cliMark) != 1 || strings.Count(host, cliTokenMk) != 1 || !created {
				t.Fatalf("points not written: %q %q %t", engine, host, created)
			}
			return
		}
		if engine != "engine-v1\n" || host != "host-v1\n" || created {
			t.Fatalf("points not restored: %q %q %t", engine, host, created)
		}
	}
	written(true)
	out := mustCursor(t, append([]string{"patch", "extension", "off"}, at...)...)
	if !strings.Contains(out, "extension off\n") {
		t.Fatalf("switch off: %s", out)
	}
	written(false)
	f := patchState(t, cfgPath)
	if f.Extension || !f.Has("molten-login") || !f.Has("token-deliver") || len(f.Effective()) != 0 {
		t.Fatalf("switch off lost the ticks: %+v", f)
	}
	out = mustCursor(t, append([]string{"patch", "feature", "list"}, at...)...)
	if !strings.Contains(out, "molten-login held\n") || !strings.Contains(out, "token-deliver held\n") {
		t.Fatalf("list: %s", out)
	}
	mustCursor(t, append([]string{"patch", "apply"}, at...)...)
	written(false)
	mustCursor(t, append([]string{"patch", "extension", "on"}, at...)...)
	written(true)
	if f := patchState(t, cfgPath); !f.Extension || f.Status["token-deliver"] != adapters.FeaturePendingRestart {
		t.Fatalf("switch on: %+v", f)
	}
}
