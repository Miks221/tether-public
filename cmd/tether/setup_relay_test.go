package main

import (
	"bytes"
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/relaysetup"
)

func TestSetupRelayNeedsRoot(t *testing.T) {
	root := t.TempDir()
	euid := 1000
	var stdout, stderr bytes.Buffer
	code := relaysetup.Run(relaysetup.Options{
		Host:   "relay.example.com",
		GOOS:   "linux",
		Euid:   &euid,
		Root:   root,
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: forbidSetup{t},
	})
	if code == 0 || !strings.Contains(stderr.String(), "sudo") {
		t.Fatalf("linux user: exit %d stderr %q", code, stderr.String())
	}
	assertDirEmpty(t, root)

	root = t.TempDir()
	euid = 0
	stdout.Reset()
	stderr.Reset()
	code = relaysetup.Run(relaysetup.Options{
		Host:   "relay.example.com",
		GOOS:   "darwin",
		Euid:   &euid,
		Root:   root,
		Stdout: &stdout,
		Stderr: &stderr,
		Runner: forbidSetup{t},
	})
	if code == 0 || !strings.Contains(stderr.String(), "Linux") {
		t.Fatalf("other OS: exit %d stderr %q", code, stderr.String())
	}
	assertDirEmpty(t, root)

	if runtime.GOOS == "linux" {
		return
	}
	stdout.Reset()
	stderr.Reset()
	if code := cmdSetupRelay([]string{"--host", "relay.example.com"}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("setup relay ran on this system")
	}
}

func TestSetupRelayRejectsTokenOnTheCommandLine(t *testing.T) {
	secret := "super-secret-tunnel-token"
	var stdout, stderr bytes.Buffer
	code := cmdSetupRelay([]string{"--host", "relay.example.com", "--tunnel-token", secret}, strings.NewReader(secret+"\n"), &stdout, &stderr)
	if code == 0 {
		t.Fatal("a token on the command line was accepted")
	}
	if strings.Contains(stdout.String(), secret) || strings.Contains(stderr.String(), secret) {
		t.Fatal("the token was written to the output")
	}
}

type forbidSetup struct{ t *testing.T }

func (f forbidSetup) Run(context.Context, relaysetup.Command) (relaysetup.Result, error) {
	f.t.Fatal("setup ran a command")
	return relaysetup.Result{}, os.ErrInvalid
}

func assertDirEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}
