// Package v3_23_12 is the control-plane adapter for Cursor 3.23.12: the
// bridge script and its installer. Tether's own edit touches exactly three
// files of resources/app: workbench.html (one script tag), the new bridge
// script, and the workbench.html checksum in product.json.
// workbench.desktop.main.js is never modified by tether itself. A plugin
// patch unit may name other files; Rebuild writes those too, from originals
// kept in the backup. Originals are restored byte for byte.
package v3_23_12

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/fsutil"
)

const (
	Version      = "3.23.12"
	ScriptName   = "tether-bridge.js"
	workbenchDir = "out/vs/code/electron-sandbox/workbench"
	htmlKey      = "vs/code/electron-sandbox/workbench/workbench.html"
	selfCheckKey = "vs/code/electron-sandbox/workbench/workbench.js" // untouched by the patch
	manifestName = "manifest.json"
	anchorTag    = `<script src="./workbench.js" type="module"></script>`
	scriptMode   = 0o600 // the bridge script embeds the bridge key
)

//go:embed bridge.js
var bridgeTemplate string

func init() {
	adapters.Register(adapters.Adapter{
		Version:      Version,
		LoginMapping: LoginMapping,
		LoginShape:   func() adapters.LoginShape { return adapters.LoginShape{TokenDeeplink: true} },
		NewInstaller: func(app, backup string) adapters.Installer { return New(app, backup) },
		Rules:        Rules,
		CardLabels:   CardLabels,
		TurnEnd:      TurnEnd,
		ErrorKind:    ErrorKind,
	})
}

// Installer patches one resources/app directory.
type Installer struct {
	app    string
	backup string
}

// New returns an installer for appDir (Cursor's resources/app) that keeps
// its backup in backupDir.
func New(appDir, backupDir string) *Installer { return &Installer{app: appDir, backup: backupDir} }

var (
	htmlRel   = adapters.WorkbenchHTML
	scriptRel = adapters.BridgeScript
	managed   = []string{adapters.ProductJSON, htmlRel, scriptRel}
	oldTags   = regexp.MustCompile(`(?m)^[ \t]*<script src="\./(?:continue-send|tether-bridge)\.js(?:\?[^"]*)?" type="module"></script>[ \t]*\r?\n`)
	ourTag    = regexp.MustCompile(`<script src="\./tether-bridge\.js(?:\?[^"]*)?" type="module"></script>`)
	keyInJS   = regexp.MustCompile(`const TETHER_KEY = "([0-9a-f]*)";`)
	urlInJS   = regexp.MustCompile(`const TETHER_URL = ("[^"\r\n]*");`)
)

// rerender renders this build's bridge template again with the URL and key
// the installed script carries; any other difference means the script was
// written by another tether build (or edited).
func rerender(script []byte) ([]byte, error) {
	u, k := urlInJS.FindSubmatch(script), keyInJS.FindSubmatch(script)
	if u == nil || k == nil {
		return nil, errors.New("bridge script carries no URL or key")
	}
	var url string
	if err := json.Unmarshal(u[1], &url); err != nil {
		return nil, fmt.Errorf("bridge script URL: %w", err)
	}
	key, err := hex.DecodeString(string(k[1]))
	if err != nil {
		return nil, fmt.Errorf("bridge script key: %w", err)
	}
	return render(adapters.ApplyOptions{BridgeURL: url, Key: key})
}

type product struct {
	Version   string            `json:"version"`
	Checksums map[string]string `json:"checksums"`
}

type manifest struct {
	Version string       `json:"version"`
	App     string       `json:"app,omitempty"` // the resources/app directory the backup was taken from
	Created time.Time    `json:"created"`
	Files   []backedFile `json:"files"`
	Units   []string     `json:"units,omitempty"` // plugin/unit applied by the last rebuild
}

// otherInstall reports a backup taken from another install than in.app
// (a wrong --app, or a second Cursor install sharing the state directory).
func (in *Installer) otherInstall(m manifest) error {
	if m.App == "" || samePath(m.App, in.app) {
		return nil
	}
	return fmt.Errorf("cursor adapter: the patch backup in %s belongs to the install at %s, not %s; nothing changed", in.backup, m.App, in.app)
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

type backedFile struct {
	Rel     string      `json:"rel"`
	Existed bool        `json:"existed"`
	SHA256  string      `json:"sha256,omitempty"`  // hash of the original bytes
	Written string      `json:"written,omitempty"` // hash of the bytes last written
	Pending string      `json:"pending,omitempty"` // hash of the bytes a rebuild set out to write and has not confirmed
	Mode    os.FileMode `json:"mode,omitempty"`
}

func (in *Installer) path(rel string) string { return filepath.Join(in.app, filepath.FromSlash(rel)) }

// checksum is VS Code's integrity value: base64 SHA-256 without padding.
func checksum(b []byte) string {
	sum := sha256.Sum256(b)
	return base64.RawStdEncoding.EncodeToString(sum[:])
}

func (in *Installer) readProduct() (product, []byte, error) {
	raw, err := os.ReadFile(in.path("product.json"))
	if err != nil {
		return product{}, nil, fmt.Errorf("cursor adapter: product.json: %w", err)
	}
	var p product
	if err := json.Unmarshal(raw, &p); err != nil {
		return product{}, nil, fmt.Errorf("cursor adapter: product.json: %w", err)
	}
	return p, raw, nil
}

// Apply installs or refreshes tether's own bridge files. Units are applied
// by Rebuild; Apply is the explicit path with an empty unit list.
func (in *Installer) Apply(opt adapters.ApplyOptions) (adapters.Report, error) {
	return in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: opt.BridgeURL,
		Key:       opt.Key,
		Explicit:  true,
	})
}

// selfCheck: the algorithm must reproduce product.json for a file the patch
// never touches, and the current workbench.html must match its entry, before
// anything is written.
func (in *Installer) selfCheck(p product) error {
	for _, key := range []string{selfCheckKey, htmlKey} {
		want, ok := p.Checksums[key]
		if !ok {
			return fmt.Errorf("%w: product.json lists no checksum for %s", adapters.ErrInconsist, key)
		}
		raw, err := os.ReadFile(filepath.Join(in.app, "out", filepath.FromSlash(key)))
		if err != nil {
			return fmt.Errorf("cursor adapter: %s: %w", key, err)
		}
		if checksum(raw) != want {
			return fmt.Errorf("%w: %s does not match product.json", adapters.ErrInconsist, key)
		}
	}
	return nil
}

func (in *Installer) readManifest() (manifest, error) {
	raw, err := os.ReadFile(filepath.Join(in.backup, manifestName))
	if err != nil {
		return manifest{}, err
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return manifest{}, fmt.Errorf("cursor adapter: backup manifest: %w", err)
	}
	return m, nil
}

// write replaces rel and keeps the mode of the file it replaces (0644 for a
// new one).
func (in *Installer) write(rel string, data []byte) error {
	mode := os.FileMode(0o644)
	if fi, err := os.Stat(in.path(rel)); err == nil {
		mode = fi.Mode().Perm()
	}
	return in.writeMode(rel, data, mode)
}

func (in *Installer) writeMode(rel string, data []byte, mode os.FileMode) error {
	if err := fsutil.WriteFileAtomic(in.path(rel), data, mode); err != nil {
		return fmt.Errorf("cursor adapter: %w", err)
	}
	return nil
}

// exposedMode reports whether POSIX permission bits let the file's group or
// other accounts read it.
func exposedMode(mode os.FileMode) bool { return mode.Perm()&0o044 != 0 }

// underProfile reports whether the Windows path app lies inside one of the
// user's profile directories (%USERPROFILE%, %LOCALAPPDATA%), whose ACLs
// keep other accounts out. Paths compare case-insensitively, with either
// slash; empty roots are skipped.
func underProfile(app string, roots ...string) bool {
	norm := func(p string) string {
		p = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(p), `\`, "/"))
		if p == "" {
			return ""
		}
		return strings.TrimSuffix(path.Clean(p), "/")
	}
	a := norm(app)
	for _, r := range roots {
		r = norm(r)
		if r != "" && (a == r || strings.HasPrefix(a, r+"/")) {
			return true
		}
	}
	return false
}

// render fills the bridge template; values are JSON string literals. The
// card labels are not baked in: the node sends them when the script connects,
// so node.toml rules take effect without another apply.
func render(opt adapters.ApplyOptions) ([]byte, error) {
	u, _ := json.Marshal(opt.BridgeURL)
	k, _ := json.Marshal(hex.EncodeToString(opt.Key))
	out := strings.Replace(bridgeTemplate, `"__TETHER_BRIDGE_URL__"`, string(u), 1)
	out = strings.Replace(out, `"__TETHER_BRIDGE_KEY__"`, string(k), 1)
	out = strings.Replace(out, `"__TETHER_BRIDGE_PROTOCOL__"`, strconv.Itoa(adapters.BridgeProtocol), 1)
	if strings.Contains(out, "__TETHER_") {
		return nil, errors.New("cursor adapter: bridge template has unfilled placeholders")
	}
	return []byte(out), nil
}

// tagFor carries a content hash so the renderer never serves a stale copy.
func tagFor(script []byte) string {
	sum := sha256.Sum256(script)
	return `<script src="./` + ScriptName + `?v=` + hex.EncodeToString(sum[:4]) + `" type="module"></script>`
}

// withTag drops earlier bridge lines (tether's or the 10-19 continue-send
// script) and puts tag on its own line right after workbench.js's.
func withTag(html []byte, tag string) ([]byte, error) {
	clean := oldTags.ReplaceAll(html, nil)
	i := bytes.Index(clean, []byte(anchorTag))
	if i < 0 {
		return nil, errors.New("cursor adapter: workbench.html has no workbench.js script tag; layout changed")
	}
	lineStart := bytes.LastIndexByte(clean[:i], '\n') + 1
	indent := clean[lineStart:i]
	if len(bytes.TrimLeft(indent, " \t")) != 0 {
		indent = nil
	}
	end := bytes.IndexByte(clean[i:], '\n')
	if end < 0 {
		return nil, errors.New("cursor adapter: workbench.js script tag is not on its own line")
	}
	end += i + 1
	nl := []byte("\n")
	if end >= 2 && clean[end-2] == '\r' {
		nl = []byte("\r\n")
	}
	var b bytes.Buffer
	b.Write(clean[:end])
	b.Write(indent)
	b.WriteString(tag)
	b.Write(nl)
	b.Write(clean[end:])
	return b.Bytes(), nil
}

// Verify checks the install: version, every product.json checksum, the
// script tag, the bridge script and its key, and the backup.
func (in *Installer) Verify(key []byte) adapters.Report {
	rep := adapters.Report{}
	problem := func(format string, a ...any) { rep.Problems = append(rep.Problems, fmt.Sprintf(format, a...)) }
	warn := func(format string, a ...any) { rep.Warnings = append(rep.Warnings, fmt.Sprintf(format, a...)) }
	p, _, err := in.readProduct()
	if err != nil {
		problem("%v", err)
		return rep
	}
	rep.Version = p.Version
	if p.Version != Version {
		problem("Cursor %s installed, adapter supports %s", p.Version, Version)
	}
	if m, err := in.readManifest(); err == nil && m.Version != "" && m.Version != p.Version {
		rep.Status = "cursor-updated"
		if len(m.Units) > 0 {
			rep.Units = append([]string{}, m.Units...)
		}
		problem("backup is from Cursor %s and is void; patch units were not re-applied", m.Version)
		return rep
	}
	for rel, want := range p.Checksums {
		raw, err := os.ReadFile(filepath.Join(in.app, "out", filepath.FromSlash(rel)))
		switch {
		case err != nil:
			problem("checksum file missing: %s", rel)
		case checksum(raw) != want:
			problem("checksum mismatch: %s (Cursor would report a corrupt install)", rel)
		}
	}
	html, err := os.ReadFile(in.path(htmlRel))
	if err != nil {
		problem("workbench.html: %v", err)
		return rep
	}
	tags := len(ourTag.FindAll(html, -1))
	script, serr := os.ReadFile(in.path(scriptRel))
	rep.Patched = tags == 1 && serr == nil
	state := func(ok bool) string {
		if ok {
			return "patched"
		}
		return "missing"
	}
	rep.Files = []adapters.File{{Path: htmlRel, State: state(tags == 1)}, {Path: scriptRel, State: state(serr == nil)}, {Path: "product.json", State: "ok"}}
	switch {
	case tags == 0:
		problem("tether bridge not installed")
	case tags > 1:
		problem("workbench.html loads the bridge %d times", tags)
	}
	if tags > 0 && bytes.Contains(html, []byte("continue-send.js")) {
		problem("workbench.html still loads the earlier continue-send.js")
	}
	if tags > 0 && serr != nil {
		problem("bridge script missing: %s", ScriptName)
	}
	if serr == nil && key != nil {
		if m := keyInJS.FindSubmatch(script); m == nil || string(m[1]) != hex.EncodeToString(key) {
			problem("bridge key in the script differs from bridge.key; run patch apply again")
		}
	}
	if serr == nil {
		if want, err := rerender(script); err != nil || !bytes.Equal(want, script) {
			problem("%s was written by another tether build or changed since; run patch apply again", ScriptName)
		}
	}
	// the script holds the bridge key: only this account may read it
	if serr == nil {
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(in.path(scriptRel)); err == nil && exposedMode(fi.Mode()) {
				problem("%s is readable by other accounts (mode %04o) and holds the bridge key; run patch apply again", ScriptName, fi.Mode().Perm())
			}
		} else if !underProfile(in.app, os.Getenv("USERPROFILE"), os.Getenv("LOCALAPPDATA")) {
			warn("Cursor is installed outside your user profile (%s); other accounts on this computer may be able to read the bridge key in %s", in.app, ScriptName)
		}
	}
	if m, err := in.readManifest(); err != nil {
		if serr == nil {
			problem("patch backup missing; revert is not possible")
		}
	} else if m.Version == p.Version {
		if len(m.Units) > 0 {
			rep.Units = append([]string{}, m.Units...)
		}
		for _, f := range m.Files {
			// product.json is not held to the bytes tether wrote: another tool
			// may keep its own checksum entries there. The entries tether
			// answers for are compared with the files above.
			if f.Written == "" || f.Rel == adapters.ProductJSON {
				continue
			}
			raw, rerr := os.ReadFile(in.path(f.Rel))
			sum := sha256.Sum256(raw)
			if rerr != nil || hex.EncodeToString(sum[:]) != f.Written {
				problem("written file changed: %s", f.Rel)
			}
		}
	}
	return rep
}

// Backed reports whether this installer's backup directory holds a patch
// backup.
func (in *Installer) Backed() bool {
	_, err := os.Stat(filepath.Join(in.backup, manifestName))
	return err == nil
}

// Revert restores the backed-up files byte for byte, removes what the patch
// added, and deletes the backup directory. It first checks that the install
// is still the version the backup was taken from; after an in-place Cursor
// update nothing is written to the install (see staleBackup).
func (in *Installer) Revert() (adapters.Report, error) {
	m, err := in.readManifest()
	if errors.Is(err, os.ErrNotExist) {
		return adapters.Report{}, adapters.ErrNotPatched
	}
	if err != nil {
		return adapters.Report{}, err
	}
	if err := in.otherInstall(m); err != nil {
		return adapters.Report{}, err
	}
	p, _, err := in.readProduct()
	if err != nil {
		return adapters.Report{}, fmt.Errorf("%w; nothing restored", err)
	}
	if p.Version != m.Version {
		return in.staleBackup(m, p.Version)
	}
	rep := adapters.Report{Version: m.Version}
	for _, f := range m.Files {
		if !f.Existed {
			if err := os.Remove(in.path(f.Rel)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return rep, fmt.Errorf("cursor adapter: remove %s: %w", f.Rel, err)
			}
			rep.Files = append(rep.Files, adapters.File{Path: f.Rel, State: "removed"})
			continue
		}
		raw, err := os.ReadFile(filepath.Join(in.backup, filepath.FromSlash(f.Rel)))
		if err != nil {
			return rep, fmt.Errorf("cursor adapter: backup of %s: %w", f.Rel, err)
		}
		if sum := sha256.Sum256(raw); hex.EncodeToString(sum[:]) != f.SHA256 {
			return rep, fmt.Errorf("cursor adapter: backup of %s is damaged; nothing restored from it", f.Rel)
		}
		mode := f.Mode
		if mode == 0 {
			mode = 0o644
		}
		if err := fsutil.WriteFileAtomic(in.path(f.Rel), raw, mode); err != nil {
			return rep, fmt.Errorf("cursor adapter: restore %s: %w", f.Rel, err)
		}
		rep.Files = append(rep.Files, adapters.File{Path: f.Rel, State: "restored"})
	}
	if err := os.RemoveAll(in.backup); err != nil {
		return rep, fmt.Errorf("cursor adapter: clear backup: %w", err)
	}
	return rep, nil
}

// staleBackup is a revert after Cursor was updated in place: the backup holds
// another version's files, and writing them back would break the install.
// When the update replaced workbench.html there is nothing to restore: the
// files the patch added (the bridge script, which holds the bridge key) are
// removed and the stale backup goes. While the html still loads the bridge
// the revert is refused.
func (in *Installer) staleBackup(m manifest, installed string) (adapters.Report, error) {
	rep := adapters.Report{Version: installed}
	html, err := os.ReadFile(in.path(htmlRel))
	if err != nil {
		return rep, fmt.Errorf("cursor adapter: Cursor %s is installed, the backup is from %s, and workbench.html cannot be read (%v); nothing restored", installed, m.Version, err)
	}
	if ourTag.Match(html) {
		return rep, fmt.Errorf("cursor adapter: Cursor %s is installed but the backup is from %s, and workbench.html still loads the bridge; nothing restored, since the %s files would break this version: reinstall Cursor", installed, m.Version, m.Version)
	}
	for _, f := range m.Files {
		if f.Existed {
			continue // Cursor's own file, now from the new version
		}
		err := os.Remove(in.path(f.Rel))
		switch {
		case err == nil:
			rep.Files = append(rep.Files, adapters.File{Path: f.Rel, State: "removed"})
		case !errors.Is(err, os.ErrNotExist):
			return rep, fmt.Errorf("cursor adapter: remove %s: %w; the backup was kept", f.Rel, err)
		}
	}
	if err := os.RemoveAll(in.backup); err != nil {
		return rep, fmt.Errorf("cursor adapter: clear stale backup: %w", err)
	}
	rep.Warnings = append(rep.Warnings, fmt.Sprintf("Cursor %s replaced the patched %s files; nothing needed restoring, the files the patch added and the stale backup were removed", installed, m.Version))
	return rep, nil
}
