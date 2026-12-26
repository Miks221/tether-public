// Package relaysetup installs a tether relay on a Linux server: the system
// user, the binary, relay.toml, the roster, a hardened systemd service and
// a Cloudflare Tunnel run by tether's own unit. Every path is under Root
// when Root is set, and every program goes through Runner, so tests never
// call useradd, systemctl or cloudflared.
package relaysetup

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

// cloudflaredDownloads is the install page printed when cloudflared is absent.
const cloudflaredDownloads = "https://developers.cloudflare.com/cloudflare-one/connections/connect-networks/downloads/"

// errNeedCloudflared stops after the relay itself is installed.
var errNeedCloudflared = errors.New("cloudflared is not on PATH")

// Options is one setup relay run. Zero values use the real system; tests
// set Root, Euid, GOOS, Runner, LookPath, Get and Chown.
type Options struct {
	Host               string
	Port               int
	NoTunnel           bool
	ReadToken          bool
	InstallCloudflared bool
	Arch               string
	Fetch              func(context.Context, string) (io.ReadCloser, error)
	Stdin              io.Reader
	Stdout             io.Writer
	Stderr             io.Writer

	Root    string
	GOOS    string
	Euid    *int
	Version string
	Exe     string

	LookPath func(string) (string, error)
	Runner   Runner
	Get      func(context.Context, string) (int, error)
	Chown    func(path string, uid, gid int) error
}

type job struct {
	opt   Options
	ctx   context.Context
	token string
}

// Run installs the relay. It returns 0 when the relay is up and, unless
// --no-tunnel, the tunnel step finished. It writes nothing unless this is
// Linux and the effective uid is 0.
func Run(opt Options) int {
	opt = opt.normalize()
	if opt.GOOS != "linux" {
		fmt.Fprintln(opt.Stderr, "tether setup relay: it runs on Linux, as root")
		return 1
	}
	euid := currentEuid()
	if opt.Euid != nil {
		euid = *opt.Euid
	}
	if euid != 0 {
		fmt.Fprintln(opt.Stderr, "tether setup relay: it must run as root; run it again with sudo")
		return 1
	}
	if !validHost(opt.Host) {
		fmt.Fprintln(opt.Stderr, "tether setup relay: --host must be a DNS name, such as relay.example.com")
		return 2
	}
	if opt.Port < 1 || opt.Port > 65535 || opt.Port == 7431 {
		fmt.Fprintln(opt.Stderr, "tether setup relay: --port must be a TCP port other than 7431")
		return 2
	}
	if opt.NoTunnel && opt.ReadToken {
		fmt.Fprintln(opt.Stderr, "tether setup relay: --no-tunnel and --tunnel-token cannot be used together")
		return 2
	}
	if err := safeVersion(opt.Version); err != nil {
		fmt.Fprintf(opt.Stderr, "tether setup relay: %v\n", err)
		return 1
	}
	j := &job{opt: opt, ctx: context.Background()}
	if opt.ReadToken {
		token, err := readTunnelToken(opt.Stdin)
		if err != nil {
			fmt.Fprintf(opt.Stderr, "tether setup relay: %v\n", err)
			return 1
		}
		j.token = token
	}
	if err := j.install(); err != nil {
		if errors.Is(err, errNeedCloudflared) {
			again := "tether setup relay"
			if j.replayToken() {
				again = "tether setup relay --tunnel-token -"
			}
			fmt.Fprintf(opt.Stdout, "cloudflared is not installed.\nUse --install-cloudflared, or install it from\n%s\nthen run %s --host %s again.\n", cloudflaredDownloads, again, opt.Host)
			return 1
		}
		fmt.Fprintf(opt.Stderr, "tether setup relay: %v\n", err)
		return 1
	}
	return 0
}

func (o Options) normalize() Options {
	if o.Port == 0 {
		o.Port = 7430
	}
	if o.GOOS == "" {
		o.GOOS = runtime.GOOS
	}
	if o.Version == "" {
		o.Version = "dev"
	}
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Stderr == nil {
		o.Stderr = io.Discard
	}
	if o.LookPath == nil {
		o.LookPath = exec.LookPath
	}
	if o.Runner == nil {
		o.Runner = execRunner{}
	}
	if o.Get == nil {
		o.Get = defaultGet
	}
	if o.Chown == nil {
		o.Chown = osChown
	}
	return o
}

func (j *job) install() error {
	if !j.opt.NoTunnel && j.opt.InstallCloudflared {
		if _, err := j.ensureCloudflared(); err != nil {
			return err
		}
	}
	gid, err := j.ensureUser()
	if err != nil {
		return err
	}
	binChanged, err := j.installBinary()
	if err != nil {
		return err
	}
	cfg, err := j.installConfig(gid)
	if err != nil {
		return err
	}
	if err := j.activate("tether-relay", relayServiceUnit, j.disk(relayUnitPath), binChanged); err != nil {
		return err
	}
	if err := j.waitURL("http://"+cfg.Admin+"/healthz", 15*time.Second); err != nil {
		return fmt.Errorf("relay health check: %w", err)
	}
	if j.opt.NoTunnel {
		fmt.Fprintf(j.opt.Stdout, "relay is listening on %s\n", cfg.Listen)
		fmt.Fprintln(j.opt.Stdout, "the front must forward WebSockets and set CF-Connecting-IP (or an equivalent client address header)")
		j.printNext()
		return nil
	}
	if err := j.installTunnel(cfg); err != nil {
		return err
	}
	if j.token != "" {
		if port, ok := listenTCP(cfg.Listen); ok {
			fmt.Fprintf(j.opt.Stdout, "in the Cloudflare tunnel, route %s to http://127.0.0.1:%d\n", j.opt.Host, port)
		}
	}
	if err := j.waitURL("https://"+j.opt.Host+"/", 60*time.Second); err != nil {
		fmt.Fprintf(j.opt.Stdout, "https://%s/ did not answer within 60s; DNS may still be propagating\n", j.opt.Host)
		j.printNext()
		return fmt.Errorf("public HTTPS entry is not ready; correct DNS or tunnel routing and rerun setup")
	}
	j.printNext()
	return nil
}

func (j *job) printNext() {
	fmt.Fprintf(j.opt.Stdout, "tether setup --relay wss://%s\n", j.opt.Host)
	fmt.Fprintln(j.opt.Stdout, "sudo tether relay allow '<line that setup prints>'")
}

func (j *job) ensureUser() (int, error) {
	if _, err := j.idFlag("-u"); err != nil {
		_, err := j.run(Command{Path: "useradd", Args: []string{"--system", "--user-group", "--no-create-home", "--shell", "/usr/sbin/nologin", "tether"}})
		if err != nil {
			return 0, fmt.Errorf("useradd tether: %w", err)
		}
		if _, err := j.idFlag("-u"); err != nil {
			return 0, fmt.Errorf("the tether user was not created: %w", err)
		}
	}
	gid, err := j.idFlag("-g")
	if err != nil {
		return 0, fmt.Errorf("the tether group: %w", err)
	}
	return gid, nil
}

func (j *job) idFlag(flag string) (int, error) {
	res, err := j.run(Command{Path: "id", Args: []string{flag, "tether"}})
	if err != nil {
		return 0, err
	}
	return parseDecimalID(res.Stdout)
}

func parseDecimalID(s string) (int, error) {
	s = strings.TrimSpace(s)
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, errors.New("could not read the tether user id")
	}
	return n, nil
}

func (j *job) installBinary() (bool, error) {
	exe := j.opt.Exe
	if exe == "" {
		var err error
		exe, err = os.Executable()
		if err != nil {
			return false, err
		}
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			exe = resolved
		}
	}
	dir := j.disk("/opt/tether/" + j.opt.Version)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		return false, err
	}
	copied, err := copyExe(j.disk("/opt/tether/"+j.opt.Version+"/tether"), exe)
	if err != nil {
		return false, err
	}
	current, err := atomicSymlink(j.opt.Version, j.disk("/opt/tether/current"))
	if err != nil {
		return false, err
	}
	linked, err := atomicSymlink("/opt/tether/current/tether", j.disk("/usr/local/bin/tether"))
	if err != nil {
		return false, err
	}
	return copied || current || linked, nil
}

func (j *job) installConfig(gid int) (config.Relay, error) {
	tomlPath := j.disk("/etc/tether/relay.toml")
	_, err := os.Lstat(tomlPath)
	existed := err == nil
	if errors.Is(err, os.ErrNotExist) {
		if err := writeNew(tomlPath, relayTOML(j.opt.Host, j.opt.Port), 0o644); err != nil {
			return config.Relay{}, err
		}
	} else if err != nil {
		return config.Relay{}, err
	}
	cfg, err := config.LoadRelay(tomlPath)
	if err != nil {
		if !existed {
			os.Remove(tomlPath)
		}
		return config.Relay{}, fmt.Errorf("relay.toml cannot be read by tether relay: %w", err)
	}
	if !strings.EqualFold(cfg.Host, j.opt.Host) {
		return config.Relay{}, fmt.Errorf("relay.toml host is %q, not %q; leaving the file unchanged", cfg.Host, j.opt.Host)
	}
	rosterPath := j.disk(cfg.Nodes)
	if _, err := os.Lstat(rosterPath); errors.Is(err, os.ErrNotExist) {
		body := []byte("# one node per line: <node id> <public key, base64> <note>\n")
		if err := writeNew(rosterPath, body, 0o640); err != nil {
			return config.Relay{}, err
		}
		if err := j.opt.Chown(rosterPath, 0, gid); err != nil {
			os.Remove(rosterPath)
			return config.Relay{}, fmt.Errorf("roster owner: %w", err)
		}
	} else if err != nil {
		return config.Relay{}, err
	}
	return cfg, nil
}

// activate writes the unit when its bytes differ, reloads systemd when it
// wrote one, and starts the service. A service that is already running is
// restarted when the unit changed or alsoRestart is set (the binary or its
// symlink changed, or the tunnel token file changed). A service that is
// not running is enabled and started.
func (j *job) activate(unit, body, path string, alsoRestart bool) error {
	changed, err := writeIfChanged(path, []byte(body), 0o644)
	if err != nil {
		return err
	}
	active := j.isActive(unit)
	if changed {
		if err := j.systemctl("daemon-reload"); err != nil {
			return err
		}
	}
	if !active {
		return j.systemctl("enable", "--now", unit)
	}
	if changed || alsoRestart {
		return j.systemctl("restart", unit)
	}
	return nil
}

func (j *job) isActive(unit string) bool {
	res, err := j.run(Command{Path: "systemctl", Args: []string{"is-active", unit}})
	return err == nil && strings.TrimSpace(res.Stdout) == "active"
}

func (j *job) systemctl(args ...string) error {
	res, err := j.run(Command{Path: "systemctl", Args: args})
	if err != nil {
		msg := strings.TrimSpace(res.Stderr)
		if msg == "" {
			msg = err.Error()
		}
		return fmt.Errorf("systemctl %s: %s", strings.Join(args, " "), shorten(msg))
	}
	return nil
}

func (j *job) waitURL(raw string, budget time.Duration) error {
	deadline := time.Now().Add(budget)
	var last error
	for {
		code, err := j.opt.Get(j.ctx, raw)
		if err == nil && code >= 200 && code < 300 {
			return nil
		}
		if err != nil {
			last = err
		} else {
			last = fmt.Errorf("HTTP %d", code)
		}
		if !time.Now().Before(deadline) {
			return last
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-j.ctx.Done():
			timer.Stop()
			return j.ctx.Err()
		case <-timer.C:
		}
	}
}

// run is the only way setup executes a program. The tunnel token is refused
// here so it cannot ride along in an argument.
func (j *job) run(c Command) (Result, error) {
	if j.token != "" {
		blob := c.Path + "\n" + strings.Join(c.Args, "\n")
		if strings.Contains(blob, j.token) {
			return Result{}, errors.New("refusing a command that would carry the tunnel token")
		}
	}
	return j.opt.Runner.Run(j.ctx, c)
}

func readTunnelToken(r io.Reader) (string, error) {
	if r == nil {
		return "", errors.New("no stdin for the tunnel token")
	}
	line, err := readTokenLine(r)
	if err != nil {
		return "", err
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "", errors.New("the tunnel token is empty")
	}
	if len(line) > 2048 || !tunnelTokenOK(line) {
		return "", errors.New("the tunnel token must be a single line of base64")
	}
	return line, nil
}

func readTokenPlain(r io.Reader) (string, error) {
	br := bufio.NewReader(io.LimitReader(r, 4096))
	line, err := br.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return "", errors.New("could not read the tunnel token")
	}
	return line, nil
}

// tunnelTokenOK accepts one base64 token: the standard alphabet or the
// URL-safe alphabet, not a mix, with at most two trailing '='.
func tunnelTokenOK(s string) bool {
	pad := 0
	for len(s) > 0 && s[len(s)-1] == '=' {
		pad++
		s = s[:len(s)-1]
	}
	if pad > 2 || s == "" {
		return false
	}
	var std, url bool
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case c == '+' || c == '/':
			std = true
		case c == '-' || c == '_':
			url = true
		default:
			return false
		}
	}
	return !(std && url)
}

func shorten(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 200 {
		return s[:200]
	}
	return s
}
