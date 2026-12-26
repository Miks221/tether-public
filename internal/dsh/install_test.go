package dsh

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
)

const sampleProfile = `{
  "name": "dsh-profile-desktop",
  "private": true,
  "dependencies": {
    "dsh-purge": "github:example/dsh-purge"
  },
  "dsh": {
    "profile": {
      "bundles": [
        "@deepseek-ai/dsh-base",
        "dsh-purge"
      ]
    },
    "desktopNextPlugins": 1,
    "note": "keep me"
  },
  "extra": true
}
`

func TestInstallPreservesProfileAndReverses(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	profile := filepath.Join(home, "profiles", "desk")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(profile, "package.json")
	if err := os.WriteFile(pkg, []byte(sampleProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(root, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Paths.Config = cfgDir
	cfg.Listen.Local = "127.0.0.1:7421"

	if err := Install(cfg, home, "desk"); err != nil {
		t.Fatal(err)
	}
	installed, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	keys, deps, bundles, note := profileShape(t, installed)
	if !sameStrings(keys, []string{"name", "private", "dependencies", "dsh", "extra"}) {
		t.Fatalf("root keys %v", keys)
	}
	if !sameStrings(deps, []string{"dsh-purge", PackageName}) {
		t.Fatalf("dependencies %v", deps)
	}
	if !sameStrings(bundles, []string{"@deepseek-ai/dsh-base", "dsh-purge", PackageName}) {
		t.Fatalf("bundles %v", bundles)
	}
	if note != "keep me" {
		t.Fatalf("note %q", note)
	}
	var doc map[string]any
	if json.Unmarshal(installed, &doc) != nil {
		t.Fatal("installed package.json")
	}
	dep := doc["dependencies"].(map[string]any)[PackageName].(string)
	dest := filepath.Join(cfgDir, "dsh-bridge")
	if dep != "file:"+dest {
		t.Fatalf("dependency %q", dep)
	}
	link := filepath.Join(profile, "node_modules", PackageName, "index.js")
	body, err := os.ReadFile(link)
	if err != nil || !bytes.Contains(body, []byte("TetherDSHBridge")) {
		t.Fatalf("junction: %v", err)
	}
	conf, err := os.ReadFile(filepath.Join(dest, "tether.json"))
	if err != nil || bytes.Contains(conf, []byte("secret")) {
		t.Fatal(err)
	}
	if !bytes.Contains(conf, []byte(`"url": "ws://127.0.0.1:7421/dsh-bridge"`)) {
		t.Fatalf("tether.json %s", conf)
	}
	if !bytes.Contains(conf, []byte(`"profile": "desk"`)) {
		t.Fatalf("tether.json does not name the profile: %s", conf)
	}
	bak, err := os.ReadFile(pkg + ".bak")
	if err != nil || !bytes.Equal(bak, []byte(sampleProfile)) {
		t.Fatalf("backup: %v equal %v", err, bytes.Equal(bak, []byte(sampleProfile)))
	}

	if err := Install(cfg, home, "desk"); err != nil {
		t.Fatal(err)
	}
	again, _ := os.ReadFile(pkg)
	if !bytes.Equal(again, installed) {
		t.Fatal("second install rewrote package.json")
	}
	bak2, _ := os.ReadFile(pkg + ".bak")
	if !bytes.Equal(bak2, []byte(sampleProfile)) {
		t.Fatal("backup was overwritten")
	}

	res, err := Uninstall(cfg, home, "desk")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(profile, "node_modules", PackageName)); !os.IsNotExist(err) {
		t.Fatalf("link still there: %v", err)
	}
	if _, err := os.Lstat(dest); !os.IsNotExist(err) {
		t.Fatalf("package dir still there: %v", err)
	}
	restored, _ := os.ReadFile(pkg)
	if canon(t, restored) != canon(t, []byte(sampleProfile)) {
		t.Fatalf("uninstall did not reverse the profile:\n%s", restored)
	}
	bak, err = os.ReadFile(pkg + ".bak")
	if bytes.Equal(restored, []byte(sampleProfile)) {
		if res.BackupKept || err == nil {
			t.Fatal("byte-identical backup was kept")
		}
	} else if !res.BackupKept || err != nil || bytes.Equal(bak, restored) {
		t.Fatalf("a different backup should stay: kept %v err %v", res.BackupKept, err)
	}
	if _, err := Uninstall(cfg, home, "desk"); err != nil {
		t.Fatal(err)
	}
}

func TestUninstallRemovesIdenticalBackup(t *testing.T) {
	cfg, home, pkg := installedProfile(t)
	if _, err := Uninstall(cfg, home, "desk"); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pkg+".bak", restored, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Uninstall(cfg, home, "desk")
	if err != nil {
		t.Fatal(err)
	}
	if res.BackupKept {
		t.Fatal("byte-identical package.json.bak was kept")
	}
	if _, err := os.Lstat(pkg + ".bak"); !os.IsNotExist(err) {
		t.Fatalf("identical backup still present: %v", err)
	}
	note := UninstallNote("desk", false)
	if strings.Contains(note, "package.json.bak") || !strings.Contains(note, "profile desk") {
		t.Fatal(note)
	}
}

func TestUninstallKeepsDifferentBackup(t *testing.T) {
	cfg, home, pkg := installedProfile(t)
	raw, err := os.ReadFile(pkg)
	if err != nil {
		t.Fatal(err)
	}
	mutated := bytes.Replace(raw, []byte(`"note": "keep me"`), []byte("\"note\": \"keep me\",\n    \"desktopNextOnboarding\": true"), 1)
	if bytes.Equal(raw, mutated) {
		t.Fatal("installed package.json had no note to extend")
	}
	if err := os.WriteFile(pkg, mutated, 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := Uninstall(cfg, home, "desk")
	if err != nil {
		t.Fatal(err)
	}
	if !res.BackupKept {
		t.Fatal("a different package.json.bak was removed")
	}
	if _, err := os.Lstat(pkg + ".bak"); err != nil {
		t.Fatal(err)
	}
	restored, err := os.ReadFile(pkg)
	if err != nil || !bytes.Contains(restored, []byte("desktopNextOnboarding")) || bytes.Contains(restored, []byte(PackageName)) {
		t.Fatalf("restored package.json %s (%v)", restored, err)
	}
	note := UninstallNote("desk", true)
	if !strings.Contains(note, "kept package.json.bak") {
		t.Fatal(note)
	}
}

func installedProfile(t *testing.T) (config.Node, string, string) {
	t.Helper()
	root := t.TempDir()
	home := filepath.Join(root, "home")
	profile := filepath.Join(home, "profiles", "desk")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	pkg := filepath.Join(profile, "package.json")
	if err := os.WriteFile(pkg, []byte(sampleProfile), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Paths.Config = filepath.Join(root, "cfg")
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg.Listen.Local = "127.0.0.1:7421"
	if err := Install(cfg, home, "desk"); err != nil {
		t.Fatal(err)
	}
	return cfg, home, pkg
}

func TestInstallRejectsABadProfileName(t *testing.T) {
	cfg := config.Default()
	cfg.Listen.Local = "127.0.0.1:1"
	if err := Install(cfg, `C:\nope`, `..\desk`); err == nil {
		t.Fatal("profile name with a path separator was accepted")
	}
}

func profileShape(t *testing.T, raw []byte) (keys, deps, bundles []string, note string) {
	t.Helper()
	root, err := parseJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	keys = append([]string(nil), root.keys...)
	d, ok := root.get("dependencies")
	if !ok {
		t.Fatal("no dependencies")
	}
	deps = append([]string(nil), d.keys...)
	dshObj, _ := root.get("dsh")
	profile, _ := dshObj.get("profile")
	arr, _ := profile.get("bundles")
	for _, v := range arr.vals {
		s, _ := v.str()
		bundles = append(bundles, s)
	}
	n, _ := dshObj.get("note")
	note, _ = n.str()
	return keys, deps, bundles, note
}

func canon(t *testing.T, raw []byte) string {
	t.Helper()
	v, err := parseJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	out, err := v.marshal()
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
