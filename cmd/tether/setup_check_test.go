package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/relaysetup"
)

func TestSetupCheckReadOnly(tester *testing.T) {
	harness := &setupHarness{node: &scriptNode{}}
	harness.start(tester)
	var stdout, stderr bytes.Buffer
	if code := cmdSetup([]string{"check", "--config", harness.cfg, "--json"}, nil, &stdout, &stderr); code != 1 {
		tester.Fatalf("missing config check: %d", code)
	}
	if _, err := os.Stat(harness.cfg); !os.IsNotExist(err) || len(harness.runner.Cmds) != 0 {
		tester.Fatal("check modified an uninitialized machine")
	}
	if code, out, fail := harness.run(tester, []string{"--relay", "https://relay.example.com/", "--yes", "--no-pair"}, ""); code != 0 {
		tester.Fatalf("setup: %d %s %s", code, out, fail)
	}
	before := readFile(tester, harness.cfg)
	harness.runner.Cmds = nil
	stdout.Reset()
	code := cmdSetupCheck([]string{"--config", harness.cfg, "--json"}, &stdout, &stderr)
	var report struct {
		Ready  bool         `json:"ready"`
		Checks []setupCheck `json:"checks"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil || code != 0 || !report.Ready || len(report.Checks) != 5 {
		tester.Fatalf("check %d %s error %v", code, stdout.String(), err)
	}
	if readFile(tester, harness.cfg) != before {
		tester.Fatal("check rewrote config")
	}
	for _, command := range harness.runner.Cmds {
		if !strings.HasPrefix(command, "launchctl print ") {
			tester.Fatalf("check changed services: %s", command)
		}
	}
}

func TestSetupSSHRegistration(tester *testing.T) {
	harness := &setupHarness{node: &scriptNode{connectOn: 4}}
	harness.start(tester)
	previous := setupSSHCommand
	tester.Cleanup(func() { setupSSHCommand = previous })
	calls := 0
	setupSSHCommand = func(_ context.Context, host, line string) error {
		calls++
		if host != "operator@relay.example.com" || !strings.HasPrefix(line, "dev_") {
			tester.Fatalf("unexpected registration %s %s", host, line)
		}
		return nil
	}
	code, stdout, stderr := harness.run(tester, []string{"--relay", "relay.example.com", "--relay-ssh", "operator@relay.example.com", "--yes", "--no-pair"}, "")
	if code != 0 || calls != 1 {
		tester.Fatalf("registration %d calls %d %s %s", code, calls, stdout, stderr)
	}
	for _, host := range []string{"-oProxyCommand=id", "host;id", "host\nname", "host $(id)"} {
		if code, _, _ := harness.run(tester, []string{"--relay", "relay.example.com", "--relay-ssh", host, "--yes"}, ""); code != 2 {
			tester.Fatalf("accepted SSH host %q", host)
		}
	}
}

func TestSetupRelayPromptHost(tester *testing.T) {
	previousTerm, previousRun := setupTerm, setupRelayRun
	tester.Cleanup(func() { setupTerm, setupRelayRun = previousTerm, previousRun })
	setupTerm = func(io.Reader) bool { return true }
	setupRelayRun = func(options relaysetup.Options) int {
		if options.Host != "relay.example.com" || !options.NoTunnel {
			tester.Fatalf("unexpected relay options %+v", options)
		}
		return 0
	}
	var stdout, stderr bytes.Buffer
	if code := cmdSetupRelay([]string{"--no-tunnel"}, strings.NewReader("relay.example.com\n"), &stdout, &stderr); code != 0 {
		tester.Fatalf("prompt %d %s", code, stderr.String())
	}
}

func TestSetupLinuxNodeService(tester *testing.T) {
	harness := &setupHarness{node: &scriptNode{}}
	harness.start(tester)
	setupGOOS = "linux"
	setupUID = func() string { return "1000" }
	tester.Setenv("XDG_CONFIG_HOME", "")
	code, stdout, stderr := harness.run(tester, []string{"--relay", "relay.example.com", "--yes", "--no-pair"}, "")
	if code != 0 {
		tester.Fatalf("linux setup %d %s %s", code, stdout, stderr)
	}
	unitPath := filepath.Join(harness.home, ".config/systemd/user/tether-daemon.service")
	if !strings.Contains(readFile(tester, unitPath), "WantedBy=default.target") {
		tester.Fatal("missing user service")
	}
	commands := strings.Join(harness.runner.Cmds, "\n")
	for _, want := range []string{"systemctl --user daemon-reload", "systemctl --user enable tether-daemon.service", "systemctl --user restart tether-daemon.service"} {
		if !strings.Contains(commands, want) {
			tester.Fatalf("missing %s", want)
		}
	}
	if strings.Contains(commands, "sudo") || strings.Contains(commands, "launchctl") {
		tester.Fatalf("unexpected privileged service command: %s", commands)
	}
}

func TestSetupLinuxRootWritesNothing(tester *testing.T) {
	harness := &setupHarness{}
	harness.start(tester)
	setupGOOS = "linux"
	setupUID = func() string { return "0" }
	code, _, _ := harness.run(tester, []string{"--relay", "relay.example.com", "--yes"}, "")
	if code != 2 || len(harness.runner.Cmds) != 0 {
		tester.Fatal("root installed a node service")
	}
	if _, err := os.Stat(harness.cfg); !os.IsNotExist(err) {
		tester.Fatal("root wrote node configuration")
	}
}
