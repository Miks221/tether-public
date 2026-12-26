package relaysetup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
)

type ran struct {
	path   string
	args   string
	attach bool
}

type sysRunner struct {
	t      *testing.T
	user   bool
	calls  []ran
	cf     func(Command) (Result, error)
	active map[string]bool
}

func (r *sysRunner) Run(_ context.Context, c Command) (Result, error) {
	r.calls = append(r.calls, ran{c.Path, strings.Join(c.Args, " "), c.Attach})
	switch c.Path {
	case "id":
		if len(c.Args) != 2 || (c.Args[0] != "-u" && c.Args[0] != "-g") || c.Args[1] != "tether" {
			return Result{}, fmt.Errorf("unexpected id %v", c.Args)
		}
		if !r.user {
			return Result{Stderr: "no such user\n"}, errors.New("exit status 1")
		}
		return Result{Stdout: "973\n"}, nil
	case "useradd":
		want := "--system --user-group --no-create-home --shell /usr/sbin/nologin tether"
		if strings.Join(c.Args, " ") != want {
			return Result{}, fmt.Errorf("useradd %s", strings.Join(c.Args, " "))
		}
		r.user = true
		return Result{}, nil
	case "systemctl":
		joined := strings.Join(c.Args, " ")
		if strings.Contains(joined, "cloudflared") && !strings.Contains(joined, "tether-cloudflared") {
			r.t.Errorf("systemctl touched a cloudflared service: %q", joined)
		}
		if len(c.Args) > 0 && r.active != nil {
			unit := c.Args[len(c.Args)-1]
			switch c.Args[0] {
			case "is-active":
				if r.active[unit] {
					return Result{Stdout: "active\n"}, nil
				}
				return Result{Stdout: "inactive\n"}, errors.New("exit status 3")
			case "enable", "restart", "start":
				r.active[unit] = true
			}
		}
		if len(c.Args) > 0 && c.Args[0] == "is-active" {
			return Result{Stdout: "inactive\n"}, errors.New("exit status 3")
		}
		return Result{}, nil
	default:
		if r.cf != nil {
			return r.cf(c)
		}
		return Result{}, fmt.Errorf("unexpected command %s %s", c.Path, strings.Join(c.Args, " "))
	}
}

type chownCall struct {
	path     string
	uid, gid int
}

type forbidRunner struct{ t *testing.T }

func (f forbidRunner) Run(context.Context, Command) (Result, error) {
	f.t.Fatal("setup ran a command")
	return Result{}, errors.New("ran")
}

func testOpt(t *testing.T, root, goos string, euid int, run Runner) (Options, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "tether")
	if err := os.WriteFile(exe, []byte("tether-bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	opt := Options{
		Host:    "relay.example.com",
		Port:    7430,
		Root:    root,
		GOOS:    goos,
		Euid:    &euid,
		Version: "dev",
		Exe:     exe,
		Runner:  run,
		Stdout:  &stdout,
		Stderr:  &stderr,
		LookPath: func(string) (string, error) {
			return "/usr/bin/cloudflared", nil
		},
		Get:   func(context.Context, string) (int, error) { return 200, nil },
		Chown: func(string, int, int) error { return nil },
	}
	return opt, &stdout, &stderr
}

func countRan(calls []ran, path, args string) int {
	n := 0
	for _, c := range calls {
		if c.path == path && (args == "" || c.args == args) {
			n++
		}
	}
	return n
}

func assertEmpty(t *testing.T, root string) {
	t.Helper()
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("wrote %v", entries)
	}
}

func assertTokenOnlyInEnv(t *testing.T, root, token, stdout, stderr string, calls []ran) {
	t.Helper()
	if strings.Contains(stdout, token) || strings.Contains(stderr, token) {
		t.Fatal("token appeared in setup output")
	}
	for _, c := range calls {
		if strings.Contains(c.path+" "+c.args, token) {
			t.Fatalf("token appeared in command %s %s", c.path, c.args)
		}
	}
	found := false
	err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil || info == nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		body, err := os.ReadFile(path)
		if err != nil || !bytes.Contains(body, []byte(token)) {
			return nil
		}
		rel, relErr := filepath.Rel(root, path)
		if relErr != nil {
			t.Fatal(relErr)
		}
		if filepath.ToSlash(rel) != "etc/tether/cloudflared.env" {
			t.Errorf("token appeared in %s", rel)
		}
		found = true
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("token was not written to cloudflared.env")
	}
}

func TestSetupRelayFresh(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	const token = "tok-9f3c2a7e-not-real" // alloc: fake test fixture
	opt.ReadToken = true
	opt.Stdin = strings.NewReader(token + "\n")
	var urls []string
	opt.Get = func(_ context.Context, raw string) (int, error) {
		urls = append(urls, raw)
		return 200, nil
	}
	var owned []chownCall
	opt.Chown = func(path string, uid, gid int) error {
		owned = append(owned, chownCall{path, uid, gid})
		return nil
	}
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d\nstderr: %s\nstdout: %s", code, stderr.String(), stdout.String())
	}
	opt.Stdin = strings.NewReader(token + "\n")
	if code := Run(opt); code != 0 {
		t.Fatalf("rerun exit %d\nstderr: %s", code, stderr.String())
	}
	if countRan(sys.calls, "useradd", "--system --user-group --no-create-home --shell /usr/sbin/nologin tether") != 1 {
		t.Fatalf("useradd calls: %+v", sys.calls)
	}
	bin := filepath.Join(root, "opt/tether/dev/tether")
	got, err := os.ReadFile(bin)
	if err != nil || string(got) != "tether-bin" {
		t.Fatalf("binary: %q %v", got, err)
	}
	if fi, err := os.Stat(bin); err != nil || fi.Mode().Perm() != 0o755 {
		t.Fatalf("binary mode: %v", err)
	}
	if link, err := os.Readlink(filepath.Join(root, "opt/tether/current")); err != nil || link != "dev" {
		t.Fatalf("current symlink %q %v", link, err)
	}
	if link, err := os.Readlink(filepath.Join(root, "usr/local/bin/tether")); err != nil || link != "/opt/tether/current/tether" {
		t.Fatalf("bin symlink %q %v", link, err)
	}
	tomlPath := filepath.Join(root, "etc/tether/relay.toml")
	cfg, err := config.LoadRelay(tomlPath)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Listen != "127.0.0.1:7430" || cfg.Admin != "127.0.0.1:7431" || cfg.Host != "relay.example.com" || cfg.Nodes != "/etc/tether/relay-nodes" {
		t.Fatalf("relay.toml: %+v", cfg)
	}
	if fi, err := os.Stat(tomlPath); err != nil || fi.Mode().Perm() != 0o644 {
		t.Fatalf("relay.toml mode: %v", err)
	}
	roster := filepath.Join(root, "etc/tether/relay-nodes")
	body, err := os.ReadFile(roster)
	if err != nil || string(body) != "# one node per line: <node id> <public key, base64> <note>\n" {
		t.Fatalf("roster %q %v", body, err)
	}
	if fi, err := os.Stat(roster); err != nil || fi.Mode().Perm() != 0o640 {
		t.Fatalf("roster mode: %v", err)
	}
	var rosterOwned, envOwned bool
	for _, c := range owned {
		if strings.HasSuffix(c.path, "relay-nodes") && c.uid == 0 && c.gid == 973 {
			rosterOwned = true
		}
		if strings.HasSuffix(c.path, "cloudflared.env") && c.uid == 0 && c.gid == 0 {
			envOwned = true
		}
	}
	if !rosterOwned || !envOwned {
		t.Fatalf("chown calls %+v", owned)
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-relay.service"))
	if err != nil || string(unit) != relayServiceUnit {
		t.Fatalf("relay unit:\n%s", unit)
	}
	cfUnit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"After=network-online.target",
		"Wants=network-online.target",
		"EnvironmentFile=/etc/tether/cloudflared.env",
		"ExecStart=/usr/bin/cloudflared --no-autoupdate --config /etc/tether/cloudflared.yml tunnel run\n",
		"Restart=on-failure",
		"RestartSec=5",
		"DynamicUser=yes",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"ProtectKernelTunables=yes",
		"ProtectKernelModules=yes",
		"ProtectControlGroups=yes",
		"RestrictNamespaces=yes",
		"LockPersonality=yes",
		"CapabilityBoundingSet=\n",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX",
		"WantedBy=multi-user.target",
	} {
		if !strings.Contains(string(cfUnit), want) {
			t.Fatalf("cloudflared unit missing %q:\n%s", want, cfUnit)
		}
	}
	if strings.Contains(string(cfUnit), "\nUser=") || strings.Contains(string(cfUnit), token) {
		t.Fatalf("cloudflared unit:\n%s", cfUnit)
	}
	env, err := os.ReadFile(filepath.Join(root, "etc/tether/cloudflared.env"))
	if err != nil || string(env) != "TUNNEL_TOKEN="+token+"\n" { // alloc: fake test fixture
		t.Fatalf("env %q %v", env, err)
	}
	if fi, err := os.Stat(filepath.Join(root, "etc/tether/cloudflared.env")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("env mode: %v", err)
	}
	yml, err := os.ReadFile(filepath.Join(root, "etc/tether/cloudflared.yml"))
	if err != nil || strings.Contains(string(yml), "ingress:") || strings.Contains(string(yml), token) {
		t.Fatalf("token config %q %v", yml, err)
	}
	for _, c := range sys.calls {
		if strings.HasSuffix(c.path, "cloudflared") {
			t.Fatalf("token mode ran cloudflared: %+v", c)
		}
	}
	if countRan(sys.calls, "systemctl", "daemon-reload") < 1 ||
		countRan(sys.calls, "systemctl", "enable --now tether-relay") < 1 ||
		countRan(sys.calls, "systemctl", "enable --now tether-cloudflared") < 1 {
		t.Fatalf("systemctl calls: %+v", sys.calls)
	}
	if !contains(urls, "http://127.0.0.1:7431/healthz") || !contains(urls, "https://relay.example.com/") {
		t.Fatalf("urls %v", urls)
	}
	if !strings.Contains(stdout.String(), "tether setup --relay wss://relay.example.com") ||
		!strings.Contains(stdout.String(), "sudo tether relay allow '<line that setup prints>'") ||
		!strings.Contains(stdout.String(), "http://127.0.0.1:7430") {
		t.Fatalf("stdout:\n%s", stdout.String())
	}
	assertTokenOnlyInEnv(t, root, token, stdout.String(), stderr.String(), sys.calls)
}

func TestSetupRelayKeepsConfig(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, _, stderr := testOpt(t, root, "linux", 0, sys)
	opt.NoTunnel = true
	opt.LookPath = func(string) (string, error) {
		t.Fatal("looked for cloudflared")
		return "", errors.New("no")
	}
	tomlPath := filepath.Join(root, "etc/tether/relay.toml")
	kept := "# kept\nlisten = \"127.0.0.1:7000\"\nadmin = \"127.0.0.1:7001\"\nhost = \"relay.example.com\"\nnodes = \"/etc/tether/relay-nodes\"\n"
	if err := os.MkdirAll(filepath.Dir(tomlPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tomlPath, []byte(kept), 0o644); err != nil {
		t.Fatal(err)
	}
	rosterPath := filepath.Join(root, "etc/tether/relay-nodes")
	rosterKept := "# kept roster\n"
	if err := os.WriteFile(rosterPath, []byte(rosterKept), 0o640); err != nil {
		t.Fatal(err)
	}
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
	}
	got, err := os.ReadFile(tomlPath)
	if err != nil || string(got) != kept {
		t.Fatalf("relay.toml changed:\n%s", got)
	}
	if got, err := os.ReadFile(rosterPath); err != nil || string(got) != rosterKept {
		t.Fatalf("roster changed: %q", got)
	}

	badRoot := t.TempDir()
	bad := &sysRunner{t: t}
	badOpt, _, badErr := testOpt(t, badRoot, "linux", 0, bad)
	badToml := filepath.Join(badRoot, "etc/tether/relay.toml")
	invalid := "listen = \"0.0.0.0:7430\"\nadmin = \"127.0.0.1:7431\"\nhost = \"relay.example.com\"\nnodes = \"/etc/tether/relay-nodes\"\n"
	if err := os.MkdirAll(filepath.Dir(badToml), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badToml, []byte(invalid), 0o644); err != nil {
		t.Fatal(err)
	}
	if code := Run(badOpt); code == 0 {
		t.Fatal("an unreadable relay.toml was accepted")
	}
	if got, err := os.ReadFile(badToml); err != nil || string(got) != invalid {
		t.Fatalf("invalid relay.toml changed: %q", got)
	}
	if _, err := os.Stat(filepath.Join(badRoot, "etc/systemd/system/tether-relay.service")); !os.IsNotExist(err) {
		t.Fatal("systemd unit was written after relay.toml failed to load")
	}
	if !strings.Contains(badErr.String(), "relay.toml") {
		t.Fatalf("stderr %s", badErr.String())
	}
}

func TestSetupRelayNoCloudflared(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	opt.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	var urls []string
	opt.Get = func(_ context.Context, raw string) (int, error) {
		urls = append(urls, raw)
		return 200, nil
	}
	if code := Run(opt); code == 0 {
		t.Fatal("missing cloudflared exited 0")
	}
	out := stdout.String() + stderr.String()
	if !strings.Contains(out, cloudflaredDownloads) || strings.Contains(out, "--tunnel-token") {
		t.Fatalf("output:\n%s", out)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system/tether-relay.service")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service")); !os.IsNotExist(err) {
		t.Fatal("cloudflared unit was written")
	}
	for _, c := range sys.calls {
		if strings.HasSuffix(c.path, "cloudflared") {
			t.Fatalf("ran cloudflared: %+v", c)
		}
	}
	if !contains(urls, "http://127.0.0.1:7431/healthz") {
		t.Fatalf("health was not checked: %v", urls)
	}
	for _, u := range urls {
		if strings.HasPrefix(u, "https://") {
			t.Fatalf("polled %s without a tunnel", u)
		}
	}
}

func TestSetupRelayNoTunnel(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	opt.NoTunnel = true
	opt.LookPath = func(string) (string, error) {
		t.Fatal("looked for cloudflared")
		return "", errors.New("no")
	}
	var urls []string
	opt.Get = func(_ context.Context, raw string) (int, error) {
		urls = append(urls, raw)
		return 200, nil
	}
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"127.0.0.1:7430", "WebSocket", "CF-Connecting-IP"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}
	for _, c := range sys.calls {
		if strings.HasSuffix(c.path, "cloudflared") {
			t.Fatalf("ran cloudflared: %+v", c)
		}
	}
	for _, u := range urls {
		if strings.HasPrefix(u, "https://") {
			t.Fatalf("polled %s with --no-tunnel", u)
		}
	}
}

func TestTunnelTokenOnlyInEnvFile(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	const token = "super-secret-tunnel-token" // alloc: fake test fixture
	opt.ReadToken = true
	opt.Stdin = strings.NewReader(token + "\n")
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unit), token) {
		t.Fatal("token appeared in the unit file")
	}
	assertTokenOnlyInEnv(t, root, token, stdout.String(), stderr.String(), sys.calls)
}

func TestSetupRelayManagedTunnel(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555555"
	cf := &cfRunner{t: t, root: root, id: id, dnsFail: true}
	sys := &sysRunner{t: t, cf: cf.run}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	if code := Run(opt); code == 0 {
		t.Fatal("DNS pointing elsewhere was accepted")
	}
	if !strings.Contains(stderr.String(), "points") {
		t.Fatalf("stderr %s", stderr.String())
	}
	if _, err := os.Stat(filepath.Join(root, "etc/tether/cloudflared.yml")); !os.IsNotExist(err) {
		t.Fatal("yml was written when DNS points elsewhere")
	}
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service")); !os.IsNotExist(err) {
		t.Fatal("cloudflared unit was written when DNS points elsewhere")
	}
	if _, err := os.Stat(filepath.Join(root, "etc/systemd/system/tether-relay.service")); err != nil {
		t.Fatal("relay unit missing after the tunnel step stopped")
	}
	cf.dnsFail = false
	stderr.Reset()
	stdout.Reset()
	if code := Run(opt); code != 0 {
		t.Fatalf("rerun exit %d stderr %s", code, stderr.String())
	}
	yml, err := os.ReadFile(filepath.Join(root, "etc/tether/cloudflared.yml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"tunnel: " + id,
		"credentials-file: /root/.cloudflared/" + id + ".json",
		"hostname: relay.example.com",
		"service: http://127.0.0.1:7430",
		"service: http_status:404",
	} {
		if !strings.Contains(string(yml), want) {
			t.Fatalf("yml missing %q:\n%s", want, yml)
		}
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(unit), "ExecStart=/usr/bin/cloudflared --no-autoupdate --config /etc/tether/cloudflared.yml tunnel run") ||
		strings.Contains(string(unit), "EnvironmentFile=") ||
		strings.Contains(string(unit), "DynamicUser=") ||
		!strings.Contains(string(unit), "ProtectHome=read-only") ||
		!strings.Contains(string(unit), "ProtectSystem=strict") ||
		!strings.Contains(string(unit), "CapabilityBoundingSet=\n") {
		t.Fatalf("unit:\n%s", unit)
	}
	if countContaining(sys.calls, "/usr/bin/cloudflared", "tunnel create tether-relay") != 1 {
		t.Fatalf("create calls: %+v", sys.calls)
	}
	login := 0
	for _, c := range sys.calls {
		if strings.Contains(c.args, "tunnel login") {
			login++
			if !c.attach {
				t.Fatal("cloudflared tunnel login did not attach the terminal")
			}
			if !strings.Contains(c.args, "--origincert ") {
				t.Fatalf("login args %q", c.args)
			}
		}
	}
	if login != 1 {
		t.Fatalf("login ran %d times", login)
	}
	if !strings.Contains(stdout.String(), "tether setup --relay wss://relay.example.com") {
		t.Fatalf("stdout:\n%s", stdout.String())
	}
}

type cfRunner struct {
	t       *testing.T
	root    string
	id      string
	dnsFail bool
	created bool
}

func (r *cfRunner) run(c Command) (Result, error) {
	if c.Path != "/usr/bin/cloudflared" {
		return Result{}, fmt.Errorf("cloudflared path %s", c.Path)
	}
	home := ""
	for _, e := range c.Env {
		k, v, ok := strings.Cut(e, "=")
		if ok && k == "HOME" {
			home = v
		}
	}
	if home != filepath.Join(r.root, "root") {
		return Result{}, fmt.Errorf("HOME %q", home)
	}
	args := c.Args
	cert := filepath.Join(home, ".cloudflared", "cert.pem")
	if len(args) < 2 || args[0] != "--origincert" || args[1] != cert {
		return Result{}, fmt.Errorf("origincert args %q", strings.Join(args, " "))
	}
	args = args[2:]
	switch strings.Join(args, " ") {
	case "tunnel login":
		cert := filepath.Join(r.root, "root/.cloudflared/cert.pem")
		if err := os.MkdirAll(filepath.Dir(cert), 0o755); err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(cert, []byte("cert"), 0o600); err != nil {
			return Result{}, err
		}
		return Result{}, nil
	case "tunnel list -o json":
		if !r.created {
			return Result{Stdout: "[]\n"}, nil
		}
		return Result{Stdout: fmt.Sprintf("[{\"id\":%q,\"name\":\"tether-relay\"}]\n", r.id)}, nil
	case "tunnel create tether-relay":
		r.created = true
		cred := filepath.Join(r.root, "root/.cloudflared", r.id+".json")
		if err := os.MkdirAll(filepath.Dir(cred), 0o700); err != nil {
			return Result{}, err
		}
		if err := os.WriteFile(cred, []byte("{}\n"), 0o600); err != nil {
			return Result{}, err
		}
		return Result{Stdout: "Created tunnel tether-relay with id " + r.id + "\nTunnel credentials written to /root/.cloudflared/" + r.id + ".json\n"}, nil
	case "tunnel route dns tether-relay relay.example.com":
		if r.dnsFail {
			return Result{Stderr: "An A, AAAA, or CNAME record with that host already exists.\n"}, errors.New("exit status 1")
		}
		return Result{Stdout: "relay.example.com is now routed\n"}, nil
	default:
		return Result{}, fmt.Errorf("unexpected cloudflared %q", strings.Join(c.Args, " "))
	}
}

func TestDNSAlreadyThisTunnel(t *testing.T) {
	if err := dnsOutcome(Result{Stdout: "example.com is already configured to route to your tunnel\n"}, errors.New("exit status 1")); err != nil {
		t.Fatal(err)
	}
	err := dnsOutcome(Result{Stderr: "An A, AAAA, or CNAME record with that host already exists.\n"}, errors.New("exit status 1"))
	if err == nil || !strings.Contains(err.Error(), "points") {
		t.Fatalf("elsewhere: %v", err)
	}
}

func TestSetupRelayRejectsBadHost(t *testing.T) {
	for _, host := range []string{"", "https://relay.example.com", "relay.example.com:443", "1.2.3.4", "not a host", "a/b"} {
		root := t.TempDir()
		euid := 0
		var stderr bytes.Buffer
		code := Run(Options{
			Host:   host,
			GOOS:   "linux",
			Euid:   &euid,
			Root:   root,
			Stderr: &stderr,
			Runner: forbidRunner{t},
		})
		if code == 0 {
			t.Fatalf("host %q was accepted", host)
		}
		assertEmpty(t, root)
	}
}

func TestSetupRelayKeepsTokenMode(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	const token = "tok-keep-mode-abc" // alloc: fake test fixture
	opt.ReadToken = true
	opt.Stdin = strings.NewReader(token + "\n")
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
	}
	unitBefore, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil {
		t.Fatal(err)
	}
	opt.ReadToken = false
	opt.Stdin = nil
	sys.cf = func(c Command) (Result, error) {
		t.Fatalf("rerun started cloudflared: %s %s", c.Path, strings.Join(c.Args, " "))
		return Result{}, errors.New("called")
	}
	stdout.Reset()
	stderr.Reset()
	if code := Run(opt); code != 0 {
		t.Fatalf("rerun exit %d stderr %s stdout %s", code, stderr.String(), stdout.String())
	}
	env, err := os.ReadFile(filepath.Join(root, "etc/tether/cloudflared.env"))
	if err != nil || string(env) != "TUNNEL_TOKEN="+token+"\n" { // alloc: fake test fixture
		t.Fatalf("env %q %v", env, err)
	}
	unitAfter, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil || string(unitAfter) != string(unitBefore) {
		t.Fatalf("unit changed:\n%s", unitAfter)
	}
	if strings.Contains(stdout.String(), token) || strings.Contains(stderr.String(), token) {
		t.Fatal("token appeared in output")
	}
}

func TestSetupRelayTokenHintNamesTheFlag(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	const token = "sekret-token-value" // alloc: fake test fixture
	opt.ReadToken = true
	opt.Stdin = strings.NewReader(token + "\n")
	opt.LookPath = func(string) (string, error) { return "", errors.New("not found") }
	if code := Run(opt); code == 0 {
		t.Fatal("missing cloudflared exited 0")
	}
	out := stdout.String() + stderr.String()
	if !strings.Contains(out, "--tunnel-token -") || strings.Contains(out, token) {
		t.Fatalf("output:\n%s", out)
	}
}

func TestSetupRelayRestartsAfterBinaryChange(t *testing.T) {
	root := t.TempDir()
	sys := &sysRunner{t: t, active: map[string]bool{}}
	opt, _, stderr := testOpt(t, root, "linux", 0, sys)
	opt.NoTunnel = true
	if code := Run(opt); code != 0 {
		t.Fatalf("exit %d stderr %s", code, stderr.String())
	}
	if countRan(sys.calls, "systemctl", "restart tether-relay") != 0 {
		t.Fatalf("first install restarted: %+v", sys.calls)
	}
	if countRan(sys.calls, "systemctl", "enable --now tether-relay") != 1 {
		t.Fatalf("first install did not enable: %+v", sys.calls)
	}
	sys.calls = nil
	if code := Run(opt); code != 0 {
		t.Fatalf("rerun exit %d stderr %s", code, stderr.String())
	}
	if countRan(sys.calls, "systemctl", "restart tether-relay") != 1 {
		t.Fatalf("binary replace did not restart: %+v", sys.calls)
	}
	installed := filepath.Join(root, "opt/tether/dev/tether")
	opt.Exe = installed
	sys.calls = nil
	if code := Run(opt); code != 0 {
		t.Fatalf("same binary exit %d stderr %s", code, stderr.String())
	}
	if countRan(sys.calls, "systemctl", "restart tether-relay") != 0 {
		t.Fatalf("unchanged binary restarted: %+v", sys.calls)
	}
	opt.Version = "v2"
	opt.Exe = filepath.Join(t.TempDir(), "tether-v2")
	if err := os.WriteFile(opt.Exe, []byte("tether-v2"), 0o755); err != nil {
		t.Fatal(err)
	}
	sys.calls = nil
	if code := Run(opt); code != 0 {
		t.Fatalf("version exit %d stderr %s", code, stderr.String())
	}
	if countRan(sys.calls, "systemctl", "restart tether-relay") != 1 {
		t.Fatalf("new version did not restart: %+v", sys.calls)
	}
	if link, err := os.Readlink(filepath.Join(root, "opt/tether/current")); err != nil || link != "v2" {
		t.Fatalf("current symlink %q %v", link, err)
	}
}

func TestSetupRelayDropsTokenFileInManagedMode(t *testing.T) {
	root := t.TempDir()
	const id = "11111111-2222-3333-4444-555555555555"
	const token = "leftover-token-value" // alloc: fake test fixture
	envPath := filepath.Join(root, "etc/tether/cloudflared.env")
	if err := os.MkdirAll(filepath.Dir(envPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(envPath, []byte("TUNNEL_TOKEN="+token+"\n"), 0o600); err != nil { // alloc: fake test fixture
		t.Fatal(err)
	}
	cf := &cfRunner{t: t, root: root, id: id, dnsFail: true}
	sys := &sysRunner{t: t, cf: cf.run}
	opt, stdout, stderr := testOpt(t, root, "linux", 0, sys)
	if code := Run(opt); code == 0 {
		t.Fatal("DNS pointing elsewhere was accepted")
	}
	if _, err := os.Stat(envPath); err != nil {
		t.Fatalf("token file removed before the managed unit was up: %v", err)
	}
	cf.dnsFail = false
	stdout.Reset()
	stderr.Reset()
	if code := Run(opt); code != 0 {
		t.Fatalf("rerun exit %d stderr %s", code, stderr.String())
	}
	if _, err := os.Stat(envPath); !os.IsNotExist(err) {
		t.Fatalf("token file still present: %v", err)
	}
	unit, err := os.ReadFile(filepath.Join(root, "etc/systemd/system/tether-cloudflared.service"))
	if err != nil {
		t.Fatal(err)
	}
	yml, err := os.ReadFile(filepath.Join(root, "etc/tether/cloudflared.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(unit), token) || strings.Contains(string(yml), token) ||
		strings.Contains(stdout.String(), token) || strings.Contains(stderr.String(), token) {
		t.Fatal("the old token is still on disk or in the output")
	}
}

func TestTunnelTokenCharset(t *testing.T) {
	for _, s := range []string{"abcDEF012+/", "abcDEF012-_", "abcd=", "abcd==", "YQ"} {
		got, err := readTunnelToken(strings.NewReader(s + "\n"))
		if err != nil || got != s {
			t.Fatalf("%q: %v %q", s, err, got)
		}
	}
	for _, s := range []string{"has space", "a+b_c", "abc$", "====", "abc===", "   ", "tok\tken"} {
		_, err := readTunnelToken(strings.NewReader(s + "\n"))
		if err == nil {
			t.Fatalf("accepted %q", s)
		}
		if strings.Contains(err.Error(), s) {
			t.Fatalf("error echoes the token: %v", err)
		}
	}
	long := strings.Repeat("a", 2049)
	_, err := readTunnelToken(strings.NewReader(long + "\n"))
	if err == nil || strings.Contains(err.Error(), long) {
		t.Fatalf("long token: %v", err)
	}
}

func countContaining(calls []ran, path, substr string) int {
	n := 0
	for _, c := range calls {
		if c.path == path && strings.Contains(c.args, substr) {
			n++
		}
	}
	return n
}

func contains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
