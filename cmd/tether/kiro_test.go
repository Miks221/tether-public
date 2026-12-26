package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
)

func TestCLIKiro(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "kiro", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "enabled     yes") || !strings.Contains(out, "installed   no") {
		t.Fatalf("status: exit %d\n%s%s", code, out, errOut)
	}
	code, _, errOut = tether(t, "", "kiro", "list", "--config", cfg)
	if code == 0 || !strings.Contains(errOut, "Kiro has not run") {
		t.Fatalf("list without Kiro: exit %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"kiro", "read", "--config", cfg},
		{"kiro", "send", "--config", cfg, "hi"},
		{"kiro", "new", "--config", cfg, "--prompt", "hi"},
		{"kiro", "stop", "--config", cfg, "extra"},
		{"kiro", "answer", "--config", cfg, "--conversation", "c", "--request", "r"},
		{"kiro", "answer", "--config", cfg, "--conversation", "c", "--request", "r", "--option", "o", "--dismiss"},
		{"kiro", "bridge", "fly", "--config", cfg},
		{"kiro", "bridge"},
		{"kiro", "models", "--config", cfg},
		{"kiro", "fly"},
		{"kiro"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Errorf("%v: exit %d, want 2", args, code)
		}
	}
}

func TestCLIKiroModels(t *testing.T) {
	got, code, _, errOut := runModelCLI(t, `{"sent":true}`, "kiro", "send", "--conversation", "s1", "--model", "claude-opus-4.1", "go", "on")
	want := modelCall{Action: "kiro.conversation.send", Args: map[string]any{"id": "s1", "text": "go on", "model": "claude-opus-4.1"}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("send: exit %d %+v %s", code, got, errOut)
	}
	ws := t.TempDir()
	got, code, _, errOut = runModelCLI(t, `{"conversation":"s2","sent":true}`, "kiro", "new", "--workspace", ws, "--prompt", "add a test", "--model", "auto")
	want = modelCall{Action: "kiro.conversation.new", Args: map[string]any{"workspace": ws, "prompt": "add a test", "model": "auto"}}
	if code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("new: exit %d %+v %s", code, got, errOut)
	}

	models := `{"current":{"model_id":"claude-sonnet-4.5"},"models":[{"display":"Claude Sonnet 4.5","id":"claude-sonnet-4.5"},{"display":"Auto","id":"auto"}]}`
	got, code, out, errOut := runModelCLI(t, models, "kiro", "models", "--conversation", "s1")
	if want := (modelCall{Action: "kiro.models", Args: map[string]any{"id": "s1"}}); code != 0 || !reflect.DeepEqual(got, want) {
		t.Fatalf("models: exit %d %+v %s", code, got, errOut)
	}
	if !strings.Contains(out, "this conversation: claude-sonnet-4.5") || !strings.Contains(out, "Claude Sonnet 4.5") || !strings.Contains(out, "auto") {
		t.Fatalf("models output:\n%s", out)
	}
	if _, _, out, _ = runModelCLI(t, `{"models":[]}`, "kiro", "models", "--conversation", "s1"); !strings.Contains(out, "no choice of model") {
		t.Fatalf("no models: %q", out)
	}
}

// fakeKiroMain is Kiro.exe of a fake Windows install (the test binary
// copied there), run as Kiro's command line: Kiro.exe cli.js ARGS.
func fakeKiroMain() int {
	exe, _ := os.Executable()
	dir := filepath.Dir(exe)
	args := os.Args[1:]
	if os.Getenv("ELECTRON_RUN_AS_NODE") != "1" || len(args) == 0 || args[0] != filepath.Join(dir, "resources", "app", "out", "cli.js") {
		fmt.Fprintln(os.Stderr, "not run as Kiro's command line")
		return 3
	}
	args = args[1:]
	f, err := os.OpenFile(filepath.Join(dir, "args.txt"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 1
	}
	fmt.Fprintln(f, strings.Join(args, " "))
	f.Close()
	switch {
	case len(args) >= 2 && args[0] == "--install-extension":
		raw, err := os.ReadFile(args[1])
		if err != nil || os.WriteFile(filepath.Join(dir, "got.vsix"), raw, 0o600) != nil {
			return 1
		}
	case len(args) == 1 && args[0] == "--list-extensions":
		fmt.Println("tether.tether-kiro-bridge")
	}
	return 0
}

// fakeKiroCLI is a Kiro command line that records its arguments and keeps
// a copy of the package it is asked to install. On Windows it is an
// install whose bin\kiro.cmd must not be run.
func fakeKiroCLI(t *testing.T) (exe, dir string) {
	t.Helper()
	dir = t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("TETHER_AS_KIRO", "1")
		self, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(self)
		if err != nil {
			t.Fatal(err)
		}
		js := filepath.Join(dir, "resources", "app", "out", "cli.js")
		exe = filepath.Join(dir, "bin", "kiro.cmd")
		for _, d := range []string{filepath.Dir(js), filepath.Dir(exe)} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for path, body := range map[string][]byte{filepath.Join(dir, "Kiro.exe"): raw, js: nil, exe: []byte("@echo off\r\nexit /b 9\r\n")} {
			if err := os.WriteFile(path, body, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		return exe, dir
	}
	exe = filepath.Join(dir, "kiro")
	script := "#!/bin/sh\nd=$(dirname \"$0\")\necho \"$@\" >> \"$d/args.txt\"\n[ \"$1\" = \"--install-extension\" ] && cp \"$2\" \"$d/got.vsix\"\n[ \"$1\" = \"--list-extensions\" ] && echo tether.tether-kiro-bridge\nexit 0\n"
	if err := os.WriteFile(exe, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return exe, dir
}

// open opens [workspace] default, or the folder given (relative to here);
// on Windows the folder reaches Kiro without cmd.exe reading & or %.
func TestCLIOpen(t *testing.T) {
	exe, dir := fakeKiroCLI(t)
	user := t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	project := filepath.Join(user, "Documents", "A&B %PATH% ^x")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	_, _, cfg := startCLINode(t, func(c *config.Node) {
		c.Kiro.Executable = exe
		c.Workspace.Default = project
	})
	code, out, errOut := tether(t, "", "kiro", "open", "--config", cfg)
	if code != 0 || out != "ok: opened "+printable(project)+" in Kiro\n" {
		t.Fatalf("open the default: exit %d\n%s%s", code, out, errOut)
	}
	t.Chdir(filepath.Dir(project))
	if code, _, errOut := tether(t, "", "kiro", "open", "--config", cfg, filepath.Base(project)); code != 0 {
		t.Fatalf("open a relative folder: %s", errOut)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	if got := strings.Split(strings.TrimRight(strings.ReplaceAll(string(args), "\r\n", "\n"), "\n"), "\n"); len(got) != 2 || got[0] != project || got[1] != project {
		t.Fatalf("Kiro got %q, want %q twice", got, project)
	}

	_, _, plain := startCLINode(t)
	for _, verb := range [][]string{{"open"}, {"codex", "open"}, {"kiro", "open"}} {
		code, _, errOut := tether(t, "", append(verb, "--config", plain)...)
		if code != 1 || !strings.Contains(errOut, "[workspace] default is not set") {
			t.Fatalf("%v without a default: exit %d %s", verb, code, errOut)
		}
		if code, _, _ := tether(t, "", append(verb, "--config", plain, "a", "b")...); code != 2 {
			t.Fatalf("%v with two folders: exit %d", verb, code)
		}
	}
}

func kiroBridgeConfig(t *testing.T, local, exe string) (string, string) {
	t.Helper()
	root := t.TempDir()
	body := fmt.Sprintf("[listen]\nlocal = %q\n\n[paths]\nconfig = %q\nstate = %q\n\n[cursor]\nwatch = false\n\n[kiro]\nhome = %q\nexecutable = %q\n",
		local, filepath.Join(root, "config"), filepath.Join(root, "state"), filepath.Join(root, "no-kiro"), exe)
	path := filepath.Join(root, "node.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, filepath.Join(root, "config", "kiro-bridge.key")
}

func vsixFile(t *testing.T, raw []byte, name string) []byte {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name == name {
			r, _ := f.Open()
			defer r.Close()
			b, _ := io.ReadAll(r)
			return b
		}
	}
	t.Fatalf("no %s in the package", name)
	return nil
}

func TestCLIKiroBridgeInstall(t *testing.T) {
	exe, dir := fakeKiroCLI(t)
	cfg, keyPath := kiroBridgeConfig(t, "127.0.0.1:47999", exe)
	code, out, errOut := tether(t, "", "kiro", "bridge", "install", "--config", cfg)
	if code != 0 || !strings.Contains(out, "installed tether.tether-kiro-bridge") {
		t.Fatalf("install: exit %d\n%s%s", code, out, errOut)
	}
	key, err := os.ReadFile(keyPath)
	if err != nil || !regexp.MustCompile(`^[0-9a-f]{64}\n$`).Match(key) {
		t.Fatalf("key %q %v", key, err)
	}
	if fi, _ := os.Stat(keyPath); runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("key mode %v", fi.Mode())
	}
	raw, err := os.ReadFile(filepath.Join(dir, "got.vsix"))
	if err != nil {
		t.Fatal(err)
	}
	var conf struct {
		URL     string `json:"url"`
		KeyFile string `json:"keyFile"`
	}
	if err := json.Unmarshal(vsixFile(t, raw, "extension/tether.json"), &conf); err != nil || conf.URL != "ws://127.0.0.1:47999/kiro-bridge" || conf.KeyFile != keyPath {
		t.Fatalf("tether.json %+v %v", conf, err)
	}
	if bytes.Contains(raw, bytes.TrimSpace(key)) {
		t.Fatal("the package holds the key")
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.txt"))
	fields := strings.Fields(string(args))
	if len(fields) != 3 || fields[0] != "--install-extension" || fields[2] != "--force" {
		t.Fatalf("args %q", args)
	}
	if _, err := os.Stat(strings.Trim(fields[1], `"`)); err == nil {
		t.Fatal("the package was left behind")
	}
	// a second install keeps the key a running bridge already holds
	if code, _, errOut := tether(t, "", "kiro", "bridge", "install", "--config", cfg); code != 0 {
		t.Fatalf("reinstall: %s", errOut)
	}
	if again, _ := os.ReadFile(keyPath); !bytes.Equal(again, key) {
		t.Fatal("reinstall changed the key")
	}
	code, out, _ = tether(t, "", "kiro", "bridge", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "installed   yes") || !strings.Contains(out, "key         yes") {
		t.Fatalf("status: exit %d\n%s", code, out)
	}
	code, _, errOut = tether(t, "", "kiro", "bridge", "uninstall", "--config", cfg)
	args, _ = os.ReadFile(filepath.Join(dir, "args.txt"))
	if code != 0 || !strings.Contains(string(args), "--uninstall-extension tether.tether-kiro-bridge") {
		t.Fatalf("uninstall: exit %d %s %q", code, errOut, args)
	}
	if _, err := os.Stat(keyPath); err == nil {
		t.Fatal("uninstall kept the key")
	}

	other, _ := kiroBridgeConfig(t, "127.0.0.2:47999", exe)
	if code, _, errOut := tether(t, "", "kiro", "bridge", "install", "--config", other); code != 1 || !strings.Contains(errOut, "127.0.0.1 or [::1]") {
		t.Fatalf("another loopback listen.local: exit %d %s", code, errOut)
	}
}
