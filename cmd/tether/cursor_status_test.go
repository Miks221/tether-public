package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
)

// patchedFeatureApp is a resigning install with the engine file, after one
// apply, and the feature catalog set to the engine's build when sum is
// empty.
func patchedFeatureApp(t *testing.T, local string, features []string) (cfgPath, app, engine string, cfg config.Node) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	t.Setenv("TETHER_NODE", "")
	t.Setenv("TETHER_RELAY", "")
	t.Setenv("TETHER_NODE_ID", "")
	cfgPath, app = resigningApp(t, local)
	body := []byte("engine-v1\n")
	engine = filepath.Join(app, filepath.FromSlash(cliEngineRel))
	if err := os.MkdirAll(filepath.Dir(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, body, 0o644); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(body)
	setCLIFeatureSum(t, hex.EncodeToString(sum[:]))
	script := &cliSign{}
	signCommand = script.run
	t.Cleanup(func() { signCommand = nil })
	var err error
	if cfg, _, _, err = loadConfig(cfgPath); err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(cfg.CursorPatchPath(), patchfile.File{Features: features, Extension: true, SignIdentity: cliIdentity}); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	return cfgPath, app, engine, cfg
}

func setCLIFeatureSum(t *testing.T, sum string) {
	t.Helper()
	testFeatures = func(string) []adapters.Feature { return []adapters.Feature{cliFeature(sum)} }
	t.Cleanup(func() { testFeatures = nil })
}

// A write that stopped with product.json missing left a snapshot. apply
// and revert put it back before they read product.json, and succeed.
func TestApplyAndRevertRecoverBeforeReadingProductJSON(t *testing.T) {
	for _, verb := range []string{"apply", "revert"} {
		t.Run(verb, func(t *testing.T) {
			local := "127.0.0.1:7451"
			if verb == "revert" {
				local = "127.0.0.1:7452"
			}
			cfgPath, app, _, cfg := patchedFeatureApp(t, local, nil)
			bundle, _ := featureop.Bundle(app)
			if _, err := featureop.Take(bundle, cfg.Paths.State, guardSides(cfg)...); err != nil {
				t.Fatal(err)
			}
			product := filepath.Join(app, "product.json")
			if err := os.Remove(product); err != nil {
				t.Fatal(err)
			}
			if code, out, errOut := cursorCmd(t, "patch", verb, "--config", cfgPath, "--app", app); code != 0 {
				t.Fatalf("%s after the crash: %d %s %s", verb, code, out, errOut)
			}
			if _, err := os.Stat(product); err != nil {
				t.Fatalf("product.json not restored: %v", err)
			}
			if snaps, _ := filepath.Glob(filepath.Join(filepath.Dir(bundle), ".tether-bundle-snap-*")); len(snaps) != 0 {
				t.Fatalf("snapshots left: %v", snaps)
			}
		})
	}
}

// patch apply saves the statuses its own report gives, with the owner's
// list kept: written into the package is pending-restart, left out by the
// preview is unsupported.
func TestApplyCommitStoresReportedStatusesCLI(t *testing.T) {
	cfgPath, app, _, cfg := patchedFeatureApp(t, "127.0.0.1:7453", []string{"molten-login"})
	setApplied := func() {
		t.Helper()
		f, err := patchfile.Load(cfg.CursorPatchPath())
		if err != nil {
			t.Fatal(err)
		}
		f.Status = map[string]string{"molten-login": adapters.FeatureApplied}
		if err := patchfile.Save(cfg.CursorPatchPath(), f); err != nil {
			t.Fatal(err)
		}
	}
	setApplied()
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply: %d %s %s", code, out, errOut)
	}
	f, err := patchfile.Load(cfg.CursorPatchPath())
	if err != nil || !f.Has("molten-login") || f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("written feature: %+v %v", f, err)
	}
	setApplied()
	setCLIFeatureSum(t, hex.EncodeToString(make([]byte, sha256.Size)))
	if code, out, errOut := cursorCmd(t, "patch", "apply", "--config", cfgPath, "--app", app); code != 0 {
		t.Fatalf("apply on another build: %d %s %s", code, out, errOut)
	}
	f, err = patchfile.Load(cfg.CursorPatchPath())
	if err != nil || !f.Has("molten-login") || f.Status["molten-login"] != adapters.FeatureUnsupported {
		t.Fatalf("feature the preview left out: %+v %v", f, err)
	}
}
