package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/dsh"
)

func TestCLIDSH(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, _, errOut := tether(t, "", "dsh", "list", "--config", cfg)
	if code == 0 || !strings.Contains(errOut, "not installed") {
		t.Fatalf("list without DSH: exit %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"dsh"},
		{"dsh", "fly"},
		{"dsh", "read", "--config", cfg},
		{"dsh", "bridge"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
	code, _, errOut = tether(t, "", "dsh", "bridge", "install", "--node", "http://127.0.0.1:9", "--config", cfg)
	if code != 2 || !strings.Contains(errOut, "not accepted") {
		t.Fatalf("remote bridge install: %d %s", code, errOut)
	}
	t.Setenv("TETHER_NODE", "http://127.0.0.1:9")
	code, _, errOut = tether(t, "", "dsh", "bridge", "uninstall", "--config", cfg)
	if code != 2 || !strings.Contains(errOut, "TETHER_NODE") {
		t.Fatalf("env bridge install: %d %s", code, errOut)
	}
}

func TestCLIDSHSendJSON(t *testing.T) {
	id := "session-11111111-1111-4111-8111-111111111111"
	got, code, out, errOut := runModelCLI(t, `{"sent":true}`,
		"dsh", "send", "--conversation", id, "--model", "deepseek-official/deepseek-flash", "--effort", "high", "run", "it")
	want := modelCall{Action: "dsh.conversation.send", Args: map[string]any{
		"id": id, "text": "run it", "model": "deepseek-official/deepseek-flash", "effort": "high",
	}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("send: exit %d %+v\n%s%s", code, got, out, errOut)
	}
	got, code, out, errOut = runModelCLI(t, `{"models":[{"id":"deepseek-official/deepseek-flash","display":"Flash","efforts":["off","high","max"],"default_effort":"high"}],"current":{"model_id":"deepseek-official/deepseek-flash","effort":"max"}}`,
		"dsh", "models", "--json")
	if code != 0 || !strings.Contains(out, `"default_effort": "high"`) || got.Action != "dsh.models" {
		t.Fatalf("models --json: exit %d %+v %s", code, got, out)
	}
}

func TestCLIDSHBridgeInstall(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	profile := filepath.Join(home, "profiles", "desk")
	if err := os.MkdirAll(profile, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(profile, "package.json"), []byte(`{
  "name": "dsh-profile-desk",
  "dependencies": {"dsh-purge": "file:./keep"},
  "dsh": {"profile": {"bundles": ["dsh-purge"]}, "desktopNextPlugins": 1}
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	cfgDir := filepath.Join(root, "cfg")
	state := filepath.Join(root, "state")
	tomlPath := filepath.Join(root, "node.toml")
	body := "[listen]\nlocal = \"127.0.0.1:7421\"\n[paths]\nconfig = '" + cfgDir + "'\nstate = '" + state + "'\n[dsh]\nhome = '" + home + "'\nprofile = \"desk\"\n"
	if err := os.WriteFile(tomlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := tether(t, "", "dsh", "bridge", "status", "--config", tomlPath); code != 1 || !strings.Contains(out, "installed   no") {
		t.Fatalf("status before install: %d\n%s", code, out)
	}
	code, out, errOut := tether(t, "", "dsh", "bridge", "install", "--config", tomlPath)
	if code != 0 || !strings.Contains(out, "restart DSH") {
		t.Fatalf("install: %d\n%s%s", code, out, errOut)
	}
	raw, err := os.ReadFile(filepath.Join(profile, "package.json"))
	if err != nil || !strings.Contains(string(raw), "tether-dsh-bridge") || !strings.Contains(string(raw), "desktopNextPlugins") {
		t.Fatalf("profile %s %v", raw, err)
	}
	if code, out, _ := tether(t, "", "dsh", "bridge", "status", "--config", tomlPath); code != 0 || !strings.Contains(out, dsh.BridgeVersion()+" (this build's)") {
		t.Fatalf("status after install: %d\n%s", code, out)
	}
	// a bundle an earlier build installed: it does not tell what a conversation does
	bundle := filepath.Join(cfgDir, "dsh-bridge")
	if err := os.WriteFile(filepath.Join(bundle, "package.json"), []byte(`{"name":"tether-dsh-bridge","version":"0.1.0","main":"./index.js"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "index.js"), []byte("// an earlier bridge\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := tether(t, "", "dsh", "bridge", "status", "--config", tomlPath); code != 1 || !strings.Contains(out, "installed   0.1.0, this build has "+dsh.BridgeVersion()+": out of date") {
		t.Fatalf("status of an earlier bundle: %d\n%s", code, out)
	}
	// the same version with other bytes is not this build's either
	if err := os.WriteFile(filepath.Join(bundle, "package.json"), []byte(`{"version":"`+dsh.BridgeVersion()+`"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := tether(t, "", "dsh", "bridge", "status", "--config", tomlPath); code != 1 || !strings.Contains(out, "out of date") {
		t.Fatalf("status of a changed bundle: %d\n%s", code, out)
	}
	code, out, errOut = tether(t, "", "dsh", "bridge", "uninstall", "--config", tomlPath, "--profile", "desk")
	if code != 0 || !strings.Contains(out, "restart DSH") {
		t.Fatalf("uninstall: %d\n%s%s", code, out, errOut)
	}
}
