package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/relay"
)

// writeRelayConfig writes a relay.toml with listen and admin and returns
// its path.
func writeRelayConfig(t *testing.T, listen, admin string) string {
	t.Helper()
	dir := t.TempDir()
	body := fmt.Sprintf("listen = %q\nadmin = %q\nhost = \"relay.example.com\"\nnodes = '%s'\n", listen, admin, filepath.Join(dir, "relay-nodes"))
	path := filepath.Join(dir, "relay.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRelayExitsOnAPublicListen(t *testing.T) {
	for _, c := range []struct{ listen, admin string }{
		{"0.0.0.0:7430", "127.0.0.1:7431"},
		{"203.0.113.5:7430", "127.0.0.1:7431"},
		{"[::]:7430", "127.0.0.1:7431"},
		{"127.0.0.1:0", "0.0.0.0:7431"},
	} {
		path := writeRelayConfig(t, c.listen, c.admin)
		var stdout, stderr bytes.Buffer
		start := time.Now()
		code := run([]string{"relay", "--config", path}, strings.NewReader(""), &stdout, &stderr)
		if code == 0 || !strings.Contains(stderr.String(), "loopback") {
			t.Fatalf("listen %s admin %s: exit %d stderr %q", c.listen, c.admin, code, stderr.String())
		}
		if c.admin == "127.0.0.1:7431" && !strings.Contains(stderr.String(), "unix socket") {
			t.Fatalf("listen %s: the error must say only loopback or a unix socket is allowed: %q", c.listen, stderr.String())
		}
		if time.Since(start) > 3*time.Second {
			t.Fatal("a refused relay must exit at once")
		}
	}
}

func TestRelayNeedsAConfig(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run([]string{"relay"}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 {
		t.Fatal("tether relay without a usable relay.toml must not run")
	}
	if runtime.GOOS != "linux" && !strings.Contains(stderr.String(), "--config") {
		t.Fatalf("off Linux the relay needs --config: %q", stderr.String())
	}
	if runtime.GOOS == "linux" && !strings.Contains(stderr.String(), "/etc/tether/relay.toml") {
		t.Fatalf("on Linux the relay reads /etc/tether/relay.toml: %q", stderr.String())
	}
	if code := run([]string{"relay", "--config", filepath.Join(t.TempDir(), "absent.toml")}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("a missing relay.toml must not run")
	}
}

func TestRelayNodeLine(t *testing.T) {
	cfgPath, _ := writeTestConfig(t, "127.0.0.1:7421")
	cfg, _, _, err := loadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// without an identity it says how to make one, and makes none
	var stdout, stderr bytes.Buffer
	if code := run([]string{"relay", "node-line", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr); code == 0 || !strings.Contains(stderr.String(), "tether init") {
		t.Fatalf("no identity: exit %d stderr %q", code, stderr.String())
	}
	if _, err := os.Stat(cfg.IdentityPath()); !os.IsNotExist(err) {
		t.Fatalf("node-line must not create an identity: %v", err)
	}
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if err := identity.Save(cfg.IdentityPath(), id); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"relay", "node-line", "--config", cfgPath}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("node-line: exit %d stderr %q", code, stderr.String())
	}
	line := strings.TrimSuffix(stdout.String(), "\n")
	if strings.Contains(line, "\n") {
		t.Fatalf("node-line prints one line: %q", stdout.String())
	}
	fields := strings.Fields(line)
	if len(fields) < 2 || fields[0] != id.ID() || fields[1] != identity.EncodePublic(id.Public()) {
		t.Fatalf("node-line: %q", line)
	}
	if host := hostName(); host != "" && strings.Join(fields[2:], " ") != host {
		t.Fatalf("node-line notes the host name %q: %q", host, line)
	}
	// the relay takes the line as it is
	nodes, err := relay.ParseRoster([]byte("# added by hand\n" + stdout.String()))
	if err != nil || !nodes[id.ID()].Equal(id.Public()) {
		t.Fatalf("the relay does not take the line: %v %v", nodes, err)
	}
	if strings.Contains(stdout.String(), "private") || strings.Contains(stderr.String(), "private") {
		t.Fatal("node-line printed something about the private key")
	}
}

func TestRelayAllowAndDeny(t *testing.T) {
	id := newTestIdentity(t)
	other := newTestIdentity(t)
	dir := t.TempDir()
	nodes := filepath.Join(dir, "nodes")
	original := "# keep\n"
	if err := os.WriteFile(nodes, []byte(original), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nodes, 0o640); err != nil {
		t.Fatal(err)
	}
	tomlPath := filepath.Join(dir, "relay.toml")
	body := fmt.Sprintf("listen = \"127.0.0.1:7430\"\nadmin = \"127.0.0.1:7431\"\nhost = \"relay.example.com\"\nnodes = %q\n", nodes)
	if err := os.WriteFile(tomlPath, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	line := relay.RosterLine(id.ID(), id.Public(), "desk by the window")
	fields := strings.Fields(line)
	var stdout, stderr bytes.Buffer
	args := append([]string{"relay", "allow", "--config", tomlPath}, fields...)
	if code := run(args, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("allow: exit %d stderr %q", code, stderr.String())
	}
	got, err := os.ReadFile(nodes)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "# keep\n"+line+"\n" {
		t.Fatalf("allow wrote %q", got)
	}
	if fi, err := os.Stat(nodes); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode after allow: %v %v", fi.Mode().Perm(), err)
	}
	stdout.Reset()
	stderr.Reset()
	forged := id.ID() + " " + identity.EncodePublic(other.Public()) + " forged"
	before := append([]byte(nil), got...)
	if code := run([]string{"relay", "allow", "--config", tomlPath, forged}, strings.NewReader(""), &stdout, &stderr); code == 0 {
		t.Fatal("a forged roster line was accepted")
	}
	if got, err = os.ReadFile(nodes); err != nil || !bytes.Equal(got, before) {
		t.Fatalf("forged allow changed the file: %q", got)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"relay", "deny", "--config", tomlPath, id.ID()}, strings.NewReader(""), &stdout, &stderr); code != 0 {
		t.Fatalf("deny: exit %d stderr %q", code, stderr.String())
	}
	if got, err = os.ReadFile(nodes); err != nil || string(got) != "# keep\n" {
		t.Fatalf("deny left %q", got)
	}
	if fi, err := os.Stat(nodes); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode after deny: %v", fi.Mode())
	}
	if err := os.Chmod(nodes, 0); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code := run([]string{"relay", "allow", "--config", tomlPath, line}, strings.NewReader(""), &stdout, &stderr)
	if code == 0 {
		return // root can still write a mode 000 file
	}
	if !strings.Contains(stderr.String(), "sudo") {
		t.Fatalf("unwritable roster: exit %d stderr %q", code, stderr.String())
	}
	if err := os.Chmod(nodes, 0o640); err != nil {
		t.Fatal(err)
	}
	if got, err = os.ReadFile(nodes); err != nil || string(got) != "# keep\n" {
		t.Fatalf("failed allow changed the file: %q err %v", got, err)
	}
}

func newTestIdentity(t *testing.T) *identity.Identity {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	return id
}
