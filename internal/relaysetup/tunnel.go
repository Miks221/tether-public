package relaysetup

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

const tunnelName = "tether-relay"

const (
	envFile   = "/etc/tether/cloudflared.env"
	ymlFile   = "/etc/tether/cloudflared.yml"
	certFile  = "/root/.cloudflared/cert.pem"
	cloudUnit = "tether-cloudflared"
)

var createdTunnelID = regexp.MustCompile(`(?i)\bwith id ([0-9a-fA-F-]{36})\b`)

func (j *job) installTunnel(cfg config.Relay) error {
	cf, err := j.ensureCloudflared()
	if err != nil {
		return err
	}
	if !filepath.IsAbs(cf) {
		cf, err = filepath.Abs(cf)
		if err != nil {
			return fmt.Errorf("cloudflared: %w", err)
		}
	}
	if err := safeAbs(cf); err != nil {
		return fmt.Errorf("cloudflared: %w", err)
	}
	port, ok := listenTCP(cfg.Listen)
	if !ok {
		return fmt.Errorf("relay listens on %q; the tunnel needs a loopback TCP port", cfg.Listen)
	}
	if j.token != "" {
		return j.tokenTunnel(cf)
	}
	// A rerun without --tunnel-token must not start a second, locally
	// managed tunnel when this install already runs on a token.
	if unit, ok := j.installedTokenUnit(); ok {
		return j.activate(cloudUnit, unit, j.disk(cloudflaredUnitPath), false)
	}
	return j.managedTunnel(cf, port)
}

// replayToken is true when this run was given a token, or when the
// installed service is already the token one. The "install cloudflared
// and run again" hint then names --tunnel-token -.
func (j *job) replayToken() bool {
	if j.token != "" {
		return true
	}
	_, ok := j.installedTokenUnit()
	return ok
}

// installedTokenUnit is the on-disk tether-cloudflared unit when a token
// file is present and that unit reads it through EnvironmentFile.
func (j *job) installedTokenUnit() (string, bool) {
	fi, err := os.Stat(j.disk(envFile))
	if err != nil || !fi.Mode().IsRegular() {
		return "", false
	}
	b, err := os.ReadFile(j.disk(cloudflaredUnitPath))
	if err != nil {
		return "", false
	}
	if !unitHasEnvFile(string(b)) {
		return "", false
	}
	return string(b), true
}

func unitHasEnvFile(text string) bool {
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if rest, ok := strings.CutPrefix(line, "EnvironmentFile="); ok && rest != "" {
			return true
		}
	}
	return false
}

func listenTCP(listen string) (int, bool) {
	if strings.HasPrefix(listen, "unix:") {
		return 0, false
	}
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return 0, false
	}
	return n, true
}

// tokenTunnel writes the token only into the root-owned environment file.
// The unit names that file and never the token.
func (j *job) tokenTunnel(cf string) error {
	body := []byte("TUNNEL_TOKEN=" + j.token + "\n")
	envChanged, err := writeSecret(j.disk(envFile), body)
	if err != nil {
		return err
	}
	if err := j.opt.Chown(j.disk(envFile), 0, 0); err != nil {
		return fmt.Errorf("tunnel token file owner: %w", err)
	}
	if _, err := writeIfChanged(j.disk(ymlFile), []byte(tokenCloudflaredYML()), 0o644); err != nil {
		return err
	}
	unit, err := cloudflaredUnit(cf, envFile, ymlFile)
	if err != nil {
		return err
	}
	if strings.Contains(unit, j.token) {
		return errors.New("refusing to write the tunnel token into the service unit")
	}
	return j.activate(cloudUnit, unit, j.disk(cloudflaredUnitPath), envChanged)
}

func (j *job) managedTunnel(cf string, port int) error {
	if _, err := os.Stat(j.disk(certFile)); errors.Is(err, os.ErrNotExist) {
		if _, err := j.run(j.cloudflared(cf, true, "tunnel", "login")); err != nil {
			return fmt.Errorf("cloudflared tunnel login: %w", err)
		}
		if _, err := os.Stat(j.disk(certFile)); err != nil {
			return fmt.Errorf("cloudflared tunnel login did not write %s", certFile)
		}
	} else if err != nil {
		return err
	}
	id, cred, err := j.ensureTunnel(cf)
	if err != nil {
		return err
	}
	if _, err := os.Stat(j.disk(cred)); err != nil {
		return fmt.Errorf("tunnel credentials file is missing at %s", cred)
	}
	res, err := j.run(j.cloudflared(cf, false, "tunnel", "route", "dns", tunnelName, j.opt.Host))
	if err := dnsOutcome(res, err); err != nil {
		return err
	}
	yml := cloudflaredYML(id, cred, j.opt.Host, port)
	if _, err := writeIfChanged(j.disk(ymlFile), []byte(yml), 0o644); err != nil {
		return err
	}
	unit, err := cloudflaredUnit(cf, "", ymlFile)
	if err != nil {
		return err
	}
	if err := j.activate(cloudUnit, unit, j.disk(cloudflaredUnitPath), false); err != nil {
		return err
	}
	// The managed unit is up. A token left from the previous mode is no
	// longer what this service reads.
	return j.removeTokenFile()
}

func (j *job) removeTokenFile() error {
	err := os.Remove(j.disk(envFile))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("tunnel token file: %w", err)
	}
	return nil
}

// cloudflared builds a command whose certificate path is the /root one
// setup stats, including when Root is a test prefix. HOME is the same
// root directory so cloudflared does not follow the caller's home.
func (j *job) cloudflared(cf string, attach bool, args ...string) Command {
	cert := j.disk(certFile)
	full := make([]string, 0, len(args)+2)
	full = append(full, "--origincert", cert)
	full = append(full, args...)
	return Command{
		Path:   cf,
		Args:   full,
		Attach: attach,
		Env:    []string{"HOME=" + j.disk("/root")},
	}
}

func (j *job) ensureTunnel(cf string) (string, string, error) {
	list, err := j.run(j.cloudflared(cf, false, "tunnel", "list", "-o", "json"))
	if err != nil {
		return "", "", fmt.Errorf("cloudflared tunnel list: %w", err)
	}
	if id, ok := findTunnel(list.Stdout, tunnelName); ok {
		return id, "/root/.cloudflared/" + id + ".json", nil
	}
	created, createErr := j.run(j.cloudflared(cf, false, "tunnel", "create", tunnelName))
	id := ""
	if again, err := j.run(j.cloudflared(cf, false, "tunnel", "list", "-o", "json")); err == nil {
		if found, ok := findTunnel(again.Stdout, tunnelName); ok {
			id = found
		}
	}
	if id == "" {
		if found, ok := findCreated(created.Stdout + "\n" + created.Stderr); ok {
			id = found
		}
	}
	if id == "" || !safeTunnelID(id) {
		if createErr != nil {
			return "", "", fmt.Errorf("cloudflared tunnel create: %w", createErr)
		}
		return "", "", errors.New("cloudflared did not create the tether-relay tunnel")
	}
	return id, credentialsFrom(created.Stdout+"\n"+created.Stderr, id), nil
}

type listedTunnel struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	DeletedAt  time.Time `json:"deletedAt"`
	DeletedAt2 time.Time `json:"deleted_at"`
}

func findTunnel(out, name string) (string, bool) {
	out = strings.TrimSpace(out)
	if out == "" || out == "null" {
		return "", false
	}
	var list []listedTunnel
	if err := json.Unmarshal([]byte(out), &list); err != nil {
		var one listedTunnel
		if json.Unmarshal([]byte(out), &one) != nil {
			return "", false
		}
		list = []listedTunnel{one}
	}
	for _, tn := range list {
		if tn.Name != name || !safeTunnelID(tn.ID) {
			continue
		}
		if !tn.DeletedAt.IsZero() || !tn.DeletedAt2.IsZero() {
			continue
		}
		return tn.ID, true
	}
	return "", false
}

func findCreated(out string) (string, bool) {
	m := createdTunnelID.FindStringSubmatch(out)
	if m == nil || !safeTunnelID(m[1]) {
		return "", false
	}
	return m[1], true
}

func credentialsFrom(out, id string) string {
	suffix := "/" + id + ".json"
	for _, field := range strings.Fields(out) {
		field = strings.Trim(field, "\"',")
		if strings.HasSuffix(field, suffix) && safeAbs(field) == nil {
			return field
		}
	}
	return "/root/.cloudflared/" + id + ".json"
}

func safeTunnelID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i, c := range id {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
				return false
			}
		}
	}
	return true
}

// dnsOutcome treats a record that already points at this tunnel as ready.
// A record that points somewhere else is an error and is left alone.
func dnsOutcome(res Result, runErr error) error {
	text := strings.ToLower(res.Stdout + "\n" + res.Stderr)
	if strings.Contains(text, "already configured to route to your tunnel") ||
		strings.Contains(text, "already routed to this tunnel") ||
		strings.Contains(text, "already points to this tunnel") {
		return nil
	}
	if runErr == nil {
		return nil
	}
	// Cloudflare's API says this when the name is already a record for
	// something other than this tunnel. A plain failure (DNS, login) is
	// reported as cloudflared said it, without claiming the record's target.
	if strings.Contains(text, "already exists") {
		return errors.New("DNS for this host already points somewhere other than the tether-relay tunnel; leaving it unchanged")
	}
	msg := strings.TrimSpace(res.Stderr)
	if msg == "" {
		msg = runErr.Error()
	}
	return fmt.Errorf("cloudflared tunnel route dns: %s", shorten(msg))
}
