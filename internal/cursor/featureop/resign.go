// Package featureop resigns a Cursor bundle after an optional feature patch.
// codesign and security are reached only through Command. The identity is one
// argv element. Ad-hoc signing (a sign argument of "-") is not a path here.
package featureop

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// ErrIdentity means the configured identity cannot be used. The bundle is
// left untouched. The error text does not include the identity.
var ErrIdentity = errors.New("featureop: sign identity refused")

// ErrSign means the signature did not match the official object's runtime
// or entitlements. The caller restores the pre-write bytes.
var ErrSign = errors.New("featureop: resign did not verify")

// ErrNoOrder means this Cursor version has no sign order, so it cannot be
// resigned. The bundle is not written. A reapply records the feature as failed.
var ErrNoOrder = errors.New("featureop: this Cursor version cannot be resigned")

// Command runs a program and returns its combined output. A non-zero exit
// is an error; the output is still returned.
type Command func(ctx context.Context, name string, args []string) ([]byte, error)

// Exec is the process Command. Tests pass their own.
func Exec(ctx context.Context, name string, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	return cmd.CombinedOutput()
}

// ValidIdentity reports whether s may be passed as a single sign argument.
// Empty, only hyphens, a leading hyphen, or a carriage return or newline
// are refused. A leading hyphen is how a value becomes another flag.
func ValidIdentity(s string) bool {
	if s == "" || strings.Trim(s, "-") == "" || strings.HasPrefix(s, "-") {
		return false
	}
	return !strings.ContainsAny(s, "\r\n")
}

// Need reports whether this write must resign. Windows never does. A write
// that changes a feature, or any later write on a bundle already resigned
// for a feature, does.
func Need(goos string, writeFeature, resigned bool) bool {
	return goos == "darwin" && (writeFeature || resigned)
}

// ManagedWrite covers additions and removals. A legacy backup can name
// units even if the switch file predates Resigned. Called under install lock.
func ManagedWrite(goos string, features bool, units []adapters.Unit, in adapters.Installer) bool {
	return features || len(units) > 0 || goos == "darwin" && in != nil && in.Backed() && len(in.Verify(nil).Units) > 0
}

// Bundle is the .app that contains resources/app at Contents/Resources/app.
func Bundle(app string) (string, bool) {
	if filepath.Base(app) != "app" {
		return "", false
	}
	res := filepath.Dir(app)
	if base := filepath.Base(res); base != "Resources" && base != "resources" {
		return "", false
	}
	contents := filepath.Dir(res)
	if filepath.Base(contents) != "Contents" {
		return "", false
	}
	return filepath.Dir(contents), true
}

// Guard runs write only after the identity matches exactly one codesigning
// identity, and resigns from the inside out afterwards. A refused identity
// or a version with no sign order does not call write. Guard holds the
// bundle lock from start to end, so another process's Recover leaves this
// snapshot alone and another Guard waits. A leftover snapshot is restored
// before the bundle is read. The snapshot holds the bundle and the Sides,
// and the committed marker is the point after which none of them is put
// back: a failed resign or commit, or a crash before the marker, restores
// all of them. Once the marker is written Guard succeeds; a snapshot it
// cannot delete is left for the next Recover.
func Guard(ctx context.Context, g GuardRequest, write func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	switch {
	case g.Lock != nil:
		if g.Bundle != "" && !g.Lock.covers(g.Bundle, g.SnapDir) {
			return errors.New("featureop: the install lock is not held for this bundle")
		}
	case g.Bundle != "":
		release, err := lockBundle(ctx, g.Bundle, g.SnapDir)
		if err != nil {
			return err
		}
		defer release()
	}
	if !Need(g.GOOS, g.WillWrite, g.Resigned) {
		if err := write(); err != nil {
			return err
		}
		if g.Commit != nil {
			if err := g.Commit(); err != nil {
				return err
			}
		}
		if g.Release != nil {
			g.Release()
		}
		return nil
	}
	if len(g.Order) == 0 {
		return ErrNoOrder
	}
	if g.Bundle != "" {
		if err := recoverLocked(g.Bundle, g.SnapDir, g.Sides); err != nil {
			if !onlyUnknown(err) {
				return err
			}
			if g.Warn != nil {
				g.Warn(err)
			}
		}
	}
	if g.Run == nil || g.Bundle == "" {
		return ErrIdentity
	}
	if err := CheckIdentity(ctx, g.Identity, g.Run); err != nil {
		return err
	}
	plan, err := ReadPlan(ctx, g.Bundle, g.Identity, g.Run, g.Order)
	if err != nil {
		return err
	}
	if lp := lockPath(g.Bundle, g.SnapDir); overlapsSide(lp, g.Sides) {
		return fmt.Errorf("featureop: a side path holds the bundle lock")
	}
	snap, err := Take(g.Bundle, g.SnapDir, g.Sides...)
	if err != nil {
		return err
	}
	if err := write(); err != nil {
		return joinRestore(snap, err)
	}
	plan.entDir = snap.dir
	if err := plan.Sign(ctx); err != nil {
		return joinRestore(snap, ErrSign)
	}
	if g.Commit != nil {
		if err := g.Commit(); err != nil {
			return joinRestore(snap, err)
		}
	}
	if beforeMark != nil {
		beforeMark()
	}
	if err := markCommitted(snap.dir); err != nil {
		return joinRestore(snap, err)
	}
	if g.Release != nil {
		g.Release()
	}
	_ = os.RemoveAll(snap.dir)
	return nil
}

// beforeMark is nil in production. Tests stop Guard here to stand in for
// a crash between Commit and the committed marker.
var beforeMark func()

func overlapsSide(path string, sides []string) bool {
	for _, s := range sides {
		if s == "" {
			continue
		}
		if abs, err := filepath.Abs(s); err == nil && !pathEscapes(abs, path) {
			return true
		}
	}
	return false
}

// joinRestore puts the snapshot back. The snapshot stays when that fails,
// and both errors are returned.
func joinRestore(snap *Snap, cause error) error {
	if snap == nil {
		return cause
	}
	if rerr := snap.Restore(); rerr != nil {
		return errors.Join(cause, rerr)
	}
	return cause
}

// GuardRequest is one guarded write.
type GuardRequest struct {
	GOOS      string
	Bundle    string
	Identity  string
	Resigned  bool
	WillWrite bool
	// Order is the version's inside-out sign order. Empty means that
	// version cannot be resigned and Guard does not write.
	Order []adapters.SignSlot
	// SnapDir is a same-volume fallback for the snapshot when the
	// bundle's parent directory cannot hold it. Empty uses only the parent.
	// Recover also looks here for a snapshot left by an earlier run, and
	// the bundle lock lives here. Every writer of one bundle passes the
	// same SnapDir.
	SnapDir string
	// Sides are files or directories outside the bundle that write or
	// Commit changes (the patch backup, bridge.key, cursor-patch.json).
	// They are snapshotted with the bundle and put back with it.
	Sides []string
	// Commit runs after a successful resign and before the snapshot is
	// marked and deleted, and after write when this request does not
	// resign. A failure restores the snapshot, Sides included.
	Commit func() error
	// Release runs once Commit has succeeded and the snapshot is marked,
	// including when deleting the snapshot fails. It drops side backups
	// that must not be undone.
	Release func()
	Run     Command
	// Lock is the install lock when the caller already holds it, taken
	// before it read what to write. Guard then does not lock again. nil
	// makes Guard take the bundle lock itself.
	Lock *Lock
	// Warn receives snapshots Recover left in place because it cannot
	// tell what they hold (ErrSnapUnknown). The write goes on.
	Warn func(error)
}

// OrderFor returns the sign order registered for a Cursor version.
// A version with no adapter, or an adapter that does not resign, returns nil.
func OrderFor(version string) []adapters.SignSlot {
	a, ok := adapters.For(version)
	if !ok || a.SignOrder == nil {
		return nil
	}
	return a.SignOrder()
}

// CheckIdentity requires s to be a single argv-safe identity that
// find-identity lists exactly once, as a whole quoted name.
func CheckIdentity(ctx context.Context, id string, run Command) error {
	if !ValidIdentity(id) || run == nil {
		return ErrIdentity
	}
	out, err := run(ctx, "/usr/bin/security", []string{"find-identity", "-v", "-p", "codesigning"})
	if err != nil || CountQuoted(string(out), id) != 1 {
		return ErrIdentity
	}
	return nil
}

// CountQuoted counts exact matches of id inside double quotes.
func CountQuoted(out, id string) int {
	n := 0
	for _, line := range strings.Split(out, "\n") {
		rest := line
		for {
			i := strings.Index(rest, `"`)
			if i < 0 {
				break
			}
			rest = rest[i+1:]
			j := strings.Index(rest, `"`)
			if j < 0 {
				break
			}
			if rest[:j] == id {
				n++
			}
			rest = rest[j+1:]
		}
	}
	return n
}

// object is one codesign target, read from the bundle before it is modified.
type object struct {
	path       string
	identifier string
	runtime    bool
	entXML     string
	keys       map[string]bool
}

// Plan is the inside-out signature of one bundle, captured before the write.
type Plan struct {
	bundle   string
	identity string
	run      Command
	entDir   string
	objects  []object
}

// objectPaths lists sign targets in order. A registered slot that is
// missing, or whose evaluated path leaves the bundle, is ErrSign.
// Paths that name the same file through a framework symlink are signed
// once, at the first slot. A Files slot includes Mach-O members only.
// A non-Mach-O file in that directory is left for the outer seal.
func objectPaths(bundle string, order []adapters.SignSlot) ([]string, error) {
	root, err := filepath.EvalSymlinks(bundle)
	if err != nil {
		return nil, ErrSign
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) error {
		canon, err := filepath.EvalSymlinks(p)
		if err != nil || pathEscapes(root, canon) {
			return ErrSign
		}
		if seen[canon] {
			return nil
		}
		seen[canon] = true
		out = append(out, p)
		return nil
	}
	for _, slot := range order {
		p := bundle
		if slot.Rel != "." {
			p = filepath.Join(bundle, filepath.FromSlash(slot.Rel))
			if pathEscapes(bundle, p) {
				return nil, ErrSign
			}
		}
		canon, err := filepath.EvalSymlinks(p)
		if err != nil || pathEscapes(root, canon) {
			return nil, ErrSign
		}
		if slot.Files {
			ents, err := os.ReadDir(p)
			if err != nil {
				return nil, ErrSign
			}
			names := make([]string, 0, len(ents))
			for _, e := range ents {
				if e.IsDir() {
					continue
				}
				names = append(names, e.Name())
			}
			sort.Strings(names)
			for _, name := range names {
				fp := filepath.Join(p, name)
				ok, err := includeMachO(root, fp)
				if err != nil {
					return nil, err
				}
				if !ok {
					continue
				}
				if err := add(fp); err != nil {
					return nil, err
				}
			}
			continue
		}
		if err := add(p); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ReadPlan reads each object's identifier, runtime flag and entitlements
// before the bundle is modified. The entitlement XML stays in memory.
func ReadPlan(ctx context.Context, bundle, identity string, run Command, order []adapters.SignSlot) (*Plan, error) {
	if len(order) == 0 {
		return nil, ErrNoOrder
	}
	if run == nil || bundle == "" || !ValidIdentity(identity) {
		return nil, ErrIdentity
	}
	paths, err := objectPaths(bundle, order)
	if err != nil {
		return nil, err
	}
	if len(paths) == 0 {
		return nil, ErrSign
	}
	plan := &Plan{bundle: bundle, identity: identity, run: run, objects: make([]object, 0, len(paths))}
	for _, p := range paths {
		dv, err := run(ctx, "/usr/bin/codesign", []string{"-dv", p})
		if err != nil && identifierOf(string(dv)) == "" {
			return nil, ErrSign
		}
		id := identifierOf(string(dv))
		if id == "" {
			return nil, ErrSign
		}
		xml, keys, err := readEntitlements(ctx, run, p)
		if err != nil {
			return nil, err
		}
		plan.objects = append(plan.objects, object{
			path: p, identifier: id, runtime: runtimeFlag(string(dv)), entXML: xml, keys: keys,
		})
	}
	return plan, nil
}

var keyRe = regexp.MustCompile(`<key>([^<]+)</key>`)

func identifierOf(dv string) string {
	for _, line := range strings.Split(dv, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Identifier=") {
			return strings.TrimPrefix(line, "Identifier=")
		}
	}
	return ""
}

func runtimeFlag(dv string) bool {
	i := strings.Index(dv, "flags=")
	if i < 0 {
		return false
	}
	rest := dv[i:]
	l := strings.Index(rest, "(")
	r := strings.Index(rest, ")")
	if l < 0 || r < l {
		return false
	}
	for _, part := range strings.Split(rest[l+1:r], ",") {
		if strings.TrimSpace(part) == "runtime" {
			return true
		}
	}
	return false
}

func entitlementXML(out string) string {
	i := strings.Index(out, "<?xml")
	if i < 0 {
		i = strings.Index(out, "<plist")
	}
	if i < 0 {
		return ""
	}
	return out[i:]
}

func entitlementKeys(xml string) map[string]bool {
	keys := map[string]bool{}
	for _, m := range keyRe.FindAllStringSubmatch(xml, -1) {
		if m[1] != "" {
			keys[m[1]] = true
		}
	}
	return keys
}

func sameKeys(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

// Sign writes each object from the inside out, then checks the bundle.
// Entitlement files exist only for the sign process.
func (p *Plan) Sign(ctx context.Context) error {
	if p == nil || p.run == nil {
		return ErrSign
	}
	for _, obj := range p.objects {
		args := []string{"--force", "--sign", p.identity, "--identifier", obj.identifier}
		if obj.runtime {
			args = append(args, "--options", "runtime")
		}
		if len(obj.keys) > 0 && obj.entXML != "" {
			if p.entDir == "" {
				return ErrSign
			}
			f, err := os.CreateTemp(p.entDir, "tether-entitlements-*.xml")
			if err != nil {
				return ErrSign
			}
			entPath := f.Name()
			defer os.Remove(entPath)
			_, werr := f.WriteString(obj.entXML)
			cerr := f.Close()
			if werr != nil || cerr != nil {
				return ErrSign
			}
			args = append(args, "--entitlements", entPath)
		}
		args = append(args, obj.path)
		if _, err := p.run(ctx, "/usr/bin/codesign", args); err != nil {
			return ErrSign
		}
	}
	if _, err := p.run(ctx, "/usr/bin/codesign", []string{"--verify", "--deep", "--strict", "--verbose=2", p.bundle}); err != nil {
		return ErrSign
	}
	for _, obj := range p.objects {
		dv, err := p.run(ctx, "/usr/bin/codesign", []string{"-dv", obj.path})
		if err != nil && identifierOf(string(dv)) == "" {
			return ErrSign
		}
		if identifierOf(string(dv)) != obj.identifier || runtimeFlag(string(dv)) != obj.runtime {
			return ErrSign
		}
		_, keys, err := readEntitlements(ctx, p.run, obj.path)
		if err != nil {
			return err
		}
		if !sameKeys(obj.keys, keys) {
			return ErrSign
		}
	}
	return nil
}

// SignatureKind is "off", "configured" or "official". It does not return the
// identity string. off means this bundle is not in the feature-resign regime.
func SignatureKind(ctx context.Context, bundle, identity string, resigned bool, run Command) (kind string, official bool) {
	if !resigned || run == nil || bundle == "" {
		return "off", false
	}
	out, err := run(ctx, "/usr/bin/codesign", []string{"-dv", bundle})
	if err != nil && !strings.Contains(string(out), "Authority=") {
		return "off", false
	}
	text := string(out)
	if ValidIdentity(identity) {
		for _, line := range strings.Split(text, "\n") {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "Authority=") && strings.TrimPrefix(line, "Authority=") == identity {
				return "configured", false
			}
		}
	}
	if strings.Contains(text, "Signature=adhoc") {
		return "off", false
	}
	if officialChain(text) {
		return "official", true
	}
	return "off", false
}

// officialChain is Apple's public certificate chain. A single Authority
// line from any other certificate is not this chain.
func officialChain(text string) bool {
	root, issuer := false, false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "Authority=") {
			continue
		}
		name := strings.TrimPrefix(line, "Authority=")
		switch {
		case name == "Apple Root CA":
			root = true
		case name == "Developer ID Certification Authority", name == "Apple Code Signing Certification Authority":
			issuer = true
		case strings.HasPrefix(name, "Apple Worldwide Developer Relations"):
			issuer = true
		}
	}
	return root && issuer
}

// includeMachO reports whether a Files-slot entry is a Mach-O image that
// stays inside the bundle. A symlink that resolves outside is ErrSign.
// Anything else is skipped.
func includeMachO(root, path string) (bool, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return false, nil
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		canon, err := filepath.EvalSymlinks(path)
		if err != nil {
			return false, nil
		}
		if pathEscapes(root, canon) {
			return false, ErrSign
		}
		return isMachO(path), nil
	}
	if !fi.Mode().IsRegular() {
		return false, nil
	}
	return isMachO(path), nil
}

// isMachO reads the file header. Fat images use the same first word as a
// Java class file; a .class file is not an image.
func isMachO(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var magic uint32
	if err := binary.Read(f, binary.BigEndian, &magic); err != nil {
		return false
	}
	switch magic {
	case 0xFEEDFACE, 0xFEEDFACF, 0xCEFAEDFE, 0xCFFAEDFE:
		return true
	case 0xCAFEBABE, 0xCAFEBABF, 0xBEBAFECA, 0xBFBAFECA:
		return !strings.EqualFold(filepath.Ext(path), ".class")
	default:
		return false
	}
}

// readEntitlements reads the entitlement XML. A signed object with no
// entitlements makes codesign exit non-zero and print no plist; that is an
// empty key set. Any other failure is ErrSign.
func readEntitlements(ctx context.Context, run Command, path string) (string, map[string]bool, error) {
	out, err := run(ctx, "/usr/bin/codesign", []string{"-d", "--entitlements", "-", "--xml", path})
	text := string(out)
	if xml := entitlementXML(text); xml != "" {
		return xml, entitlementKeys(xml), nil
	}
	if err == nil || entitlementsAbsent(text, err) {
		return "", map[string]bool{}, nil
	}
	return "", nil, ErrSign
}

func entitlementsAbsent(text string, err error) bool {
	if strings.TrimSpace(text) == "" {
		return true
	}
	low := strings.ToLower(text)
	if err != nil {
		low += " " + strings.ToLower(err.Error())
	}
	return strings.Contains(low, "no entitlements") ||
		strings.Contains(low, "entitlements not found") ||
		strings.Contains(low, "no xml entitlements")
}
