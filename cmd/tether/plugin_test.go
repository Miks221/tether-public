package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
)

// plugin run shows everything a plugin answered: the sentence, the named
// values and the table, not the sentence alone.
func TestPluginRunPrintsFieldsAndRows(t *testing.T) {
	show := func(res string) string {
		var b strings.Builder
		printPluginResult(&b, json.RawMessage(res))
		return b.String()
	}
	if got := show(`{"job":"j1","running":true}`); got != "running as j1\n" {
		t.Fatalf("job: %q", got)
	}
	if got := show(`{"message":"done"}`); got != "done\n" {
		t.Fatalf("message: %q", got)
	}
	if got := show(`{"message":"now","fields":{"plan":"pro","in_pool":true,"usage":null}}`); got != "now\n  in_pool: true\n  plan: pro\n  usage: \n" {
		t.Fatalf("fields: %q", got)
	}
	got := show(`{"message":"2 accounts","columns":["id","pct","current"],"rows":[{"id":"aa","pct":12.5,"current":true},{"id":"b\u001b[31mb","pct":null,"extra":1}]}`)
	want := "2 accounts\nid       pct   current\naa       12.5  true\nb [31mb        \n"
	if got != want {
		t.Fatalf("table:\n%q\nwant\n%q", got, want)
	}
	if got := show(`{"rows":[{"b":1,"a":"x"}]}`); got != "a  b\nx  1\n" {
		t.Fatalf("rows without columns: %q", got)
	}
	if got := show(`{"other":1}`); got != "{\"other\":1}\n" {
		t.Fatalf("unknown shape: %q", got)
	}
}

func TestPluginCLI(t *testing.T) {
	dir := t.TempDir()
	body := "id = \"demo\"\nname = \"Demo\"\nversion = \"0.1.0\"\nmode = \"on-demand\"\npermissions = [\"cursor.info\"]\n[exec]\nwindows = \"bin/demo.exe\"\ndarwin = \"bin/demo\"\nlinux = \"bin/demo\"\n" +
		"[[action]]\nname = \"echo\"\ntitle = \"Echo\"\nrisk = \"read\"\n" +
		"[[action]]\nname = \"buy\"\ntitle = \"Buy\"\nrisk = \"spend\"\n"
	if err := os.MkdirAll(filepath.Join(dir, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "plugin.toml"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "demo.exe"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bin", "demo"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	code, out, errOut := tether(t, "n\n", "plugin", "install", dir)
	if code != 2 || !strings.Contains(out, "cursor.info") || !strings.Contains(out, "echo") || !strings.Contains(out, "buy") || !strings.Contains(errOut, "not installed") {
		t.Fatalf("decline: %d\n%s%s", code, out, errOut)
	}
	for _, args := range [][]string{
		{"plugin"},
		{"plugin", "frob"},
		{"plugin", "run"},
		{"plugin", "run", "demo"},
		{"plugin", "install"},
		{"plugin", "status", "--node", "http://127.0.0.1:1", "demo"},
		{"plugin", "install", "--node", "http://127.0.0.1:1", dir},
		{"plugin", "remove", "--node", "http://127.0.0.1:1", "demo"},
		{"plugin", "unit", "--node", "http://127.0.0.1:1", "demo", "mark", "on"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want 2", args, code)
		}
	}

	_, _, cfg := startCLINode(t)
	code, out, errOut = tether(t, "", "plugin", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "no plugins") {
		t.Fatalf("empty list: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "plugin", "install", "--config", cfg, dir, "--yes")
	if code != 0 || !strings.Contains(out, "installed demo") {
		t.Fatalf("install: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "plugin", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "demo") || !strings.Contains(out, "echo") || !strings.Contains(out, "buy") {
		t.Fatalf("list: %d\n%s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "capabilities", "--config", cfg)
	if code != 0 || !strings.Contains(out, "plugin.demo.echo") || strings.Contains(out, "plugin.demo.buy") || !strings.Contains(out, "* plugin.list") {
		t.Fatalf("capabilities: %d\n%s%s", code, out, errOut)
	}

	phone, _ := addDevice(t, cfg, "phone", capability.DefaultSet())
	code, out, errOut = tether(t, "", "devices", "grant", "--config", cfg, phone.ID(), "plugin.demo.echo")
	if code != 0 || !strings.Contains(out, "plugin.demo.echo") {
		t.Fatalf("grant: %d\n%s%s", code, out, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, phone.ID(), "plugin.demo.buy"); code != 2 || !strings.Contains(errOut, "unknown action") {
		t.Fatalf("grant spend: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, phone.ID(), "plugin.nope.echo"); code != 2 {
		t.Fatalf("grant missing: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "plugin", "disable", "--config", cfg, "demo"); code != 0 {
		t.Fatalf("disable: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, phone.ID(), "plugin.demo.echo"); code != 2 || !strings.Contains(errOut, "unknown action") {
		t.Fatalf("grant while disabled: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "plugin", "enable", "--config", cfg, "demo"); code != 0 {
		t.Fatalf("enable: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, phone.ID(), "plugin.demo.echo"); code != 0 {
		t.Fatalf("grant after enable: %d %s", code, errOut)
	}
}
