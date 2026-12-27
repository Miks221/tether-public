// Package plugin is the node's plugin host: install, tree-hash trust,
// process supervision and the stdio JSON-RPC the plugin speaks.
// Concrete plugins (account switchers, route patches) do not live in this
// module.
package plugin

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

const (
	permInfo       = "cursor.info"
	permSession    = "cursor.session"
	permPatch      = "cursor.patch"
	permActivity   = "cursor.activity"
	permCodexRetry = "codex.retry"
	permAccounts   = "accounts"

	riskRead   = "read"
	riskChange = "change"
	riskSpend  = "spend"

	modeOnDemand = "on-demand"
	modeService  = "service"

	defaultTimeout = 60 * time.Second
	maxTimeout     = 10 * time.Minute

	maxNameRunes  = 80
	maxPatchUnits = 4
	maxPatchFiles = 8
)

var (
	idPattern      = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	actionNamePat  = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	paramNamePat   = regexp.MustCompile(`^[a-z][a-z0-9_]{0,31}$`)
	versionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]{0,31}$`)
)

// Manifest is one plugin.toml. Unknown keys are rejected.
type Manifest struct {
	ID          string       `toml:"id"`
	Name        string       `toml:"name"`
	Version     string       `toml:"version"`
	Mode        string       `toml:"mode"`
	Permissions []string     `toml:"permissions"`
	Requires    Requirements `toml:"requires"`
	Exec        Exec         `toml:"exec"`
	Actions     []Action     `toml:"action"`
	PatchUnits  []PatchUnit  `toml:"patch_unit"`
}

// Exec names the binary for each GOOS, relative to the plugin directory.
type Exec struct {
	Windows string `toml:"windows"`
	Darwin  string `toml:"darwin"`
	Linux   string `toml:"linux"`
}

// Action is one thing the plugin can be asked to do.
type Action struct {
	Name        string        `toml:"name"`
	Title       string        `toml:"title"`
	Risk        string        `toml:"risk"`
	TimeoutText string        `toml:"timeout"`
	Params      []Param       `toml:"param"`
	Timeout     time.Duration `toml:"-"`
}

// Param is one argument of an action. Pattern applies to string; Values to enum.
type Param struct {
	Name     string   `toml:"name"`
	Type     string   `toml:"type"`
	Pattern  string   `toml:"pattern"`
	Required bool     `toml:"required"`
	Values   []string `toml:"values"`
	re       *regexp.Regexp
}

// PatchUnit is a Cursor patch the plugin owns. tether writes the files; the
// plugin only receives copies outside the install.
type PatchUnit struct {
	ID    string   `toml:"id"`
	Files []string `toml:"files"`
	Needs string   `toml:"needs"`
}

// Parse decodes a manifest and checks its fields. It does not look at the
// plugin directory; ExecFile does that.
func Parse(raw []byte) (Manifest, error) {
	raw = bytes.TrimPrefix(raw, []byte("\xef\xbb\xbf"))
	dec := toml.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var m Manifest
	if err := dec.Decode(&m); err != nil {
		return Manifest{}, fmt.Errorf("plugin.toml: %w", err)
	}
	if err := m.validate(); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

// LoadManifest reads dir/plugin.toml and checks that this GOOS's executable
// is a regular file inside dir.
func LoadManifest(dir string) (Manifest, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "plugin.toml"))
	if err != nil {
		return Manifest{}, err
	}
	m, err := Parse(raw)
	if err != nil {
		return Manifest{}, err
	}
	if _, err := m.ExecFile(dir); err != nil {
		return Manifest{}, err
	}
	return m, nil
}

func (m *Manifest) validate() error {
	if !idPattern.MatchString(m.ID) {
		return fmt.Errorf("plugin id must match %s", idPattern)
	}
	if m.ID == "tether" {
		return errors.New("plugin id tether is reserved")
	}
	if m.Name == "" || len([]rune(m.Name)) > maxNameRunes {
		return fmt.Errorf("plugin name must be 1 to %d characters", maxNameRunes)
	}
	if !versionPattern.MatchString(m.Version) {
		return fmt.Errorf("plugin version must match %s", versionPattern)
	}
	if m.Mode != modeOnDemand && m.Mode != modeService {
		return fmt.Errorf("mode must be %s or %s", modeOnDemand, modeService)
	}
	seenPerm := map[string]bool{}
	for _, p := range m.Permissions {
		if p == permCodexRetry && m.Mode != modeService {
			return errors.New("codex.retry requires service mode")
		}
		if p != permInfo && p != permSession && p != permPatch && p != permAccounts && p != permActivity && p != permCodexRetry {
			return fmt.Errorf("permission %q is not one of cursor.info, cursor.session, cursor.patch, accounts, cursor.activity, codex.retry", p)
		}
		if seenPerm[p] {
			return fmt.Errorf("permission %q is repeated", p)
		}
		seenPerm[p] = true
	}
	if m.Exec.current() == "" {
		return fmt.Errorf("exec has no path for %s", runtime.GOOS)
	}
	if _, err := cleanRel(m.Exec.current()); err != nil {
		return fmt.Errorf("exec for %s: %w", runtime.GOOS, err)
	}
	if err := m.checkRequirements(); err != nil {
		return err
	}
	if len(m.Actions) == 0 && len(m.Requires.Capabilities) == 0 {
		return fmt.Errorf("a plugin needs at least one action")
	}
	seenAct := map[string]bool{}
	for i := range m.Actions {
		a := &m.Actions[i]
		if !actionNamePat.MatchString(a.Name) {
			return fmt.Errorf("action name must match %s", actionNamePat)
		}
		if seenAct[a.Name] {
			return fmt.Errorf("action %q is repeated", a.Name)
		}
		seenAct[a.Name] = true
		if a.Title == "" || len([]rune(a.Title)) > maxNameRunes {
			return fmt.Errorf("action %s title must be 1 to %d characters", a.Name, maxNameRunes)
		}
		if a.Risk != riskRead && a.Risk != riskChange && a.Risk != riskSpend {
			return fmt.Errorf("action %s risk must be read, change or spend", a.Name)
		}
		d, err := parseTimeout(a.TimeoutText)
		if err != nil {
			return fmt.Errorf("action %s: %w", a.Name, err)
		}
		a.Timeout = d
		if a.TimeoutText == "" {
			a.TimeoutText = d.String()
		}
		seenParam := map[string]bool{}
		for j := range a.Params {
			p := &a.Params[j]
			if err := p.validate(); err != nil {
				return fmt.Errorf("action %s: %w", a.Name, err)
			}
			if seenParam[p.Name] {
				return fmt.Errorf("action %s parameter %q is repeated", a.Name, p.Name)
			}
			seenParam[p.Name] = true
		}
	}
	if len(m.PatchUnits) > 0 && (m.Mode != modeService || !seenPerm[permPatch]) {
		return fmt.Errorf("patch_unit is only allowed on a service plugin with cursor.patch")
	}
	if len(m.PatchUnits) > maxPatchUnits {
		return fmt.Errorf("at most %d patch units", maxPatchUnits)
	}
	seenUnit := map[string]bool{}
	for _, u := range m.PatchUnits {
		if !actionNamePat.MatchString(u.ID) {
			return fmt.Errorf("patch unit id must match %s", actionNamePat)
		}
		if seenUnit[u.ID] {
			return fmt.Errorf("patch unit %q is repeated", u.ID)
		}
		seenUnit[u.ID] = true
		if u.Needs != "reload" && u.Needs != "restart" {
			return fmt.Errorf("patch unit %s needs must be reload or restart", u.ID)
		}
		if len(u.Files) == 0 || len(u.Files) > maxPatchFiles {
			return fmt.Errorf("patch unit %s needs 1 to %d files", u.ID, maxPatchFiles)
		}
		seenFile := map[string]bool{}
		for _, f := range u.Files {
			rel, err := cleanRel(f)
			if err != nil {
				return fmt.Errorf("patch unit %s file: %w", u.ID, err)
			}
			if adapters.TetherFile(rel) {
				return fmt.Errorf("patch unit %s cannot name %s", u.ID, rel)
			}
			if seenFile[rel] {
				return fmt.Errorf("patch unit %s file %s is repeated", u.ID, rel)
			}
			seenFile[rel] = true
		}
	}
	return nil
}

func (p *Param) validate() error {
	if !paramNamePat.MatchString(p.Name) {
		return fmt.Errorf("parameter name must match %s", paramNamePat)
	}
	switch p.Type {
	case "string":
		if len(p.Values) > 0 {
			return fmt.Errorf("parameter %s is a string and cannot list values", p.Name)
		}
		if p.Pattern != "" {
			if len(p.Pattern) > 128 {
				return fmt.Errorf("parameter %s pattern is too long", p.Name)
			}
			re, err := regexp.Compile(p.Pattern)
			if err != nil {
				return fmt.Errorf("parameter %s pattern: %w", p.Name, err)
			}
			p.re = re
		}
	case "enum":
		if p.Pattern != "" {
			return fmt.Errorf("parameter %s is an enum and cannot have a pattern", p.Name)
		}
		if len(p.Values) == 0 || len(p.Values) > 32 {
			return fmt.Errorf("parameter %s needs 1 to 32 values", p.Name)
		}
		seen := map[string]bool{}
		for _, v := range p.Values {
			if v == "" || len(v) > 64 || seen[v] {
				return fmt.Errorf("parameter %s has an empty, repeated or oversized value", p.Name)
			}
			seen[v] = true
		}
	case "bool", "int":
		if p.Pattern != "" || len(p.Values) > 0 {
			return fmt.Errorf("parameter %s cannot have a pattern or values", p.Name)
		}
	default:
		return fmt.Errorf("parameter %s type must be string, enum, bool or int", p.Name)
	}
	return nil
}

func parseTimeout(s string) (time.Duration, error) {
	if s == "" {
		return defaultTimeout, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil || d <= 0 || d > maxTimeout {
		return 0, fmt.Errorf("timeout must be a duration from 1ns to 10m")
	}
	return d, nil
}

func (e Exec) current() string {
	switch runtime.GOOS {
	case "windows":
		return e.Windows
	case "darwin":
		return e.Darwin
	case "linux":
		return e.Linux
	default:
		return ""
	}
}

// ExecFile is the absolute path of this GOOS's executable inside root.
func (m Manifest) ExecFile(root string) (string, error) {
	rel, err := cleanRel(m.Exec.current())
	if err != nil {
		return "", err
	}
	full := filepath.Join(root, filepath.FromSlash(rel))
	back, err := filepath.Rel(root, full)
	if err != nil || back == ".." || strings.HasPrefix(filepath.ToSlash(back), "../") {
		return "", fmt.Errorf("exec path leaves the plugin directory")
	}
	fi, err := os.Lstat(full)
	if err != nil {
		return "", fmt.Errorf("exec %s: %w", rel, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return "", fmt.Errorf("exec %s is not a regular file", rel)
	}
	return full, nil
}

// Grantable is plugin.<id>.<action> for every action that is not spend,
// in manifest order. Spend stays off the dynamic grant table.
func (m Manifest) Grantable() []string {
	out := make([]string, 0, len(m.Actions))
	for _, a := range m.Actions {
		if a.Risk == riskSpend {
			continue
		}
		out = append(out, "plugin."+m.ID+"."+a.Name)
	}
	return out
}

func (m Manifest) action(name string) *Action {
	for i := range m.Actions {
		if m.Actions[i].Name == name {
			return &m.Actions[i]
		}
	}
	return nil
}

func (m Manifest) hasPerm(p string) bool {
	for _, x := range m.Permissions {
		if x == p {
			return true
		}
	}
	return false
}

// cleanRel rejects absolute paths and any "." or ".." segment. The result
// uses forward slashes.
func cleanRel(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("empty path")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("absolute path")
	}
	slash := filepath.ToSlash(p)
	if strings.HasPrefix(slash, "/") || strings.Contains(slash, ":") {
		return "", fmt.Errorf("absolute path")
	}
	parts := strings.Split(slash, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("path must stay inside the plugin directory")
		}
	}
	return path.Join(parts...), nil
}
