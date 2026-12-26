package v3_32_24

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/fsutil"
)

const transformTimeout = 60 * time.Second

// maxPatchFile is the most bytes one patch-unit file may be. Tests lower it.
var maxPatchFile int64 = 64 << 20

var (
	pluginIDPat = regexp.MustCompile(`^[a-z][a-z0-9-]{1,31}$`)
	unitIDPat   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
)

// original is the backed-up bytes of one resources/app file.
type original struct {
	rel     string
	data    []byte
	existed bool
	mode    os.FileMode
	fresh   bool // blob was written during this rebuild and is not in the old manifest yet
}

type writtenSnap struct {
	rel           string
	prev          []byte
	existed       bool
	mode          os.FileMode
	parent        string
	parentMode    os.FileMode
	restoreParent bool
}

// PreviewFeatures is the installer's feature screen without writing.
// A version mismatch ignores the backup: an explicit rebuild voids it and
// reads the files now on disk.
func (in *Installer) PreviewFeatures(version, goos string, features []adapters.Feature) ([]adapters.Feature, []adapters.FeatureState) {
	man, manOK, err := in.loadManifest()
	if err != nil || (manOK && man.Version != version) {
		manOK = false
	}
	apply, states, _ := in.screenFeatures(version, goos, features, man, manOK)
	return apply, states
}

// Rebuild replays tether's bridge edit and the enabled patch units from the
// backup originals, then writes the result. A transform error writes nothing.
// A failed write puts back the bytes those files had at the start.
func (in *Installer) Rebuild(ctx context.Context, opt adapters.RebuildOptions) (adapters.Report, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !bridgeOK(opt.BridgeURL, opt.Key) {
		return adapters.Report{}, errors.New("cursor adapter: apply needs a 32-byte key and a loopback ws:// bridge URL")
	}
	p, rawProduct, err := in.readProduct()
	if err != nil {
		return adapters.Report{}, err
	}
	man, manOK, err := in.loadManifest()
	if err != nil {
		return adapters.Report{}, err
	}
	if manOK {
		if err := in.otherInstall(man); err != nil {
			return adapters.Report{}, err
		}
		if man.Version != p.Version {
			rep := adapters.Report{Version: p.Version, Status: "cursor-updated"}
			if len(man.Units) > 0 {
				rep.Units = append([]string{}, man.Units...)
			}
			// An explicit apply onto this adapter's version may drop a stale
			// backup and start again. Any other mismatch, including a unit
			// rebuild, leaves the new Cursor files alone.
			if opt.Explicit && serves(p.Version) {
				if err := os.RemoveAll(in.backup); err != nil {
					return rep, fmt.Errorf("cursor adapter: void backup: %w", err)
				}
				manOK = false
				man = manifest{}
			} else if !serves(p.Version) {
				return rep, fmt.Errorf("%w: found %s, adapter is %s; cursor-updated; backup is void; units not re-applied", adapters.ErrVersion, p.Version, buildList())
			} else {
				return rep, fmt.Errorf("cursor adapter: cursor-updated; backup is from %s; units not re-applied", man.Version)
			}
		}
	}
	if !serves(p.Version) {
		return adapters.Report{Version: p.Version}, fmt.Errorf("%w: found %s, adapter is %s", adapters.ErrVersion, p.Version, buildList())
	}
	if err := in.selfCheck(p); err != nil {
		return adapters.Report{Version: p.Version}, err
	}
	goos := opt.FeatureOS
	if goos == "" {
		goos = runtime.GOOS
	}
	apply, states, optional := in.screenFeatures(p.Version, goos, opt.Features, man, manOK)
	allowed := map[string]bool{}
	featUnits := make([]adapters.Unit, 0, len(apply))
	for _, f := range apply {
		allowed[f.Name] = true
		featUnits = append(featUnits, featureUnit(f, p.Version))
	}
	units, err := normalizeUnits(append(append([]adapters.Unit{}, opt.Units...), featUnits...), allowed)
	if err != nil {
		return adapters.Report{Version: p.Version}, err
	}
	pluginUnits := false
	for _, u := range units {
		if u.Plugin != adapters.FeaturePlugin {
			pluginUnits = true
			break
		}
	}
	if len(units) > 0 && opt.StateDir == "" {
		return adapters.Report{Version: p.Version}, errors.New("cursor adapter: patch units need a state directory and a transform")
	}
	if pluginUnits && opt.Transform == nil {
		return adapters.Report{Version: p.Version}, errors.New("cursor adapter: patch units need a state directory and a transform")
	}
	in.newModes = optional
	defer func() { in.newModes = nil }()

	hadManifest := manOK
	originals, err := in.gather(p, man, manOK, units, optional)
	if err != nil {
		in.discardFresh(originals, !hadManifest)
		return adapters.Report{Version: p.Version}, err
	}
	if !manOK {
		html := originals[htmlRel]
		if html != nil && ourTag.Match(html.data) {
			in.discardFresh(originals, true)
			return adapters.Report{}, errors.New("cursor adapter: workbench.html already carries a tether tag but no backup exists; reinstall Cursor or remove the line by hand")
		}
	}
	if err := in.persistFresh(originals); err != nil {
		in.discardFresh(originals, !hadManifest)
		return adapters.Report{Version: p.Version}, err
	}

	content, err := in.compose(ctx, opt, originals, units, man, rawProduct)
	if err != nil {
		in.discardFresh(originals, !hadManifest)
		return adapters.Report{Version: p.Version}, err
	}
	// The originals, and what is about to be written, are on record before
	// the install is touched: a rebuild that stops half way (a crash, a kill)
	// is replayed from them. Without this the next rebuild would take a
	// half-written file for an original, or for another tool's change.
	// From here on a failure keeps the backup; the files are put back.
	want := hashesOf(content)
	if err := in.saveManifest(p.Version, originals, lastWritten(man), want, man.Units, man, hadManifest); err != nil {
		in.discardFresh(originals, !hadManifest)
		return adapters.Report{Version: p.Version}, err
	}
	wrote, snaps, err := in.commit(content, originals)
	if err != nil {
		in.rollback(snaps)
		return adapters.Report{Version: p.Version}, err
	}
	if err := in.saveManifest(p.Version, originals, want, nil, unitIDs(units), man, hadManifest); err != nil {
		in.rollback(snaps)
		return adapters.Report{Version: p.Version}, err
	}
	rep := in.Verify(opt.Key)
	rep.Wrote = wrote
	rep.Features = states
	return rep, nil
}

func bridgeOK(url string, key []byte) bool {
	if len(key) != 32 {
		return false
	}
	return strings.HasPrefix(url, "ws://127.0.0.1:") || strings.HasPrefix(url, "ws://localhost:") || strings.HasPrefix(url, "ws://[::1]:")
}

func (in *Installer) loadManifest() (manifest, bool, error) {
	m, err := in.readManifest()
	if errors.Is(err, os.ErrNotExist) {
		return manifest{}, false, nil
	}
	if err != nil {
		return manifest{}, false, err
	}
	return m, true, nil
}

func (in *Installer) screenFeatures(version, goos string, features []adapters.Feature, man manifest, manOK bool) (apply []adapters.Feature, states []adapters.FeatureState, optional map[string]os.FileMode) {
	optional = map[string]os.FileMode{}
	listed := map[string]bool{}
	for _, f := range features {
		listed[f.Name] = true
	}
	for _, f := range features {
		status := adapters.FeatureUnsupported
		files, named := adapters.FilesOf(f, version)
		if goos != "windows" && f.Name != "" && f.Transform != nil && unitIDPat.MatchString(f.Name) {
			status = adapters.FeatureApplied
			for _, dep := range f.Requires {
				if !listed[dep] {
					status = adapters.FeatureNeeds(dep)
					break
				}
			}
			if status == adapters.FeatureApplied && !named {
				status = adapters.FeatureUnsupported
			}
			if status != adapters.FeatureApplied {
				files = nil
			}
			for _, rel := range files {
				raw, found, err := in.featureOriginal(rel, man, manOK)
				want := ""
				if f.Builds != nil && f.Builds[version] != nil {
					want = f.Builds[version][rel]
				}
				sum := sha256.Sum256(raw)
				nAnch := 1
				if f.Anchor != nil && err == nil && found {
					nAnch = f.Anchor(rel, raw)
				}
				switch {
				case err != nil || !found || want == "" || want != hex.EncodeToString(sum[:]):
					status = adapters.FeatureUnsupported
				case nAnch == 0 && f.MissUnsupported:
					status = adapters.FeatureUnsupported
				case nAnch != 1:
					status = adapters.FeatureFailed
				default:
					continue
				}
				break
			}
		}
		states = append(states, adapters.FeatureState{Name: f.Name, Status: status})
		if status != adapters.FeatureApplied {
			continue
		}
		apply = append(apply, f)
		for _, nf := range f.NewFiles {
			mode := nf.Mode
			if mode == 0 {
				mode = 0o600
			}
			optional[nf.Rel] = mode
		}
	}
	return apply, states, optional
}

func (in *Installer) featureOriginal(rel string, man manifest, manOK bool) ([]byte, bool, error) {
	if manOK {
		if bf, ok := manifestFile(man, rel); ok && bf.Existed {
			raw, err := os.ReadFile(filepath.Join(in.backup, filepath.FromSlash(rel)))
			return raw, err == nil, err
		}
	}
	raw, err := os.ReadFile(in.path(rel))
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return raw, true, nil
}

func featureUnit(f adapters.Feature, version string) adapters.Unit {
	files, _ := adapters.FilesOf(f, version)
	for _, nf := range f.NewFiles {
		files = append(files, nf.Rel)
	}
	return adapters.Unit{Plugin: adapters.FeaturePlugin, ID: f.Name, Files: files}
}

func (in *Installer) dispatchTransform(ctx context.Context, opt adapters.RebuildOptions, u adapters.Unit, files []adapters.TransformFile) error {
	if u.Plugin == adapters.FeaturePlugin {
		return transformFeature(opt.Features, u.ID, files)
	}
	if opt.Transform == nil {
		return errors.New("cursor adapter: no transform")
	}
	return opt.Transform(ctx, u.Plugin, u.ID, files)
}

func transformFeature(features []adapters.Feature, id string, files []adapters.TransformFile) error {
	var feat *adapters.Feature
	for i := range features {
		if features[i].Name == id {
			feat = &features[i]
			break
		}
	}
	if feat == nil || feat.Transform == nil {
		return errors.New("cursor adapter: no feature transform")
	}
	for _, file := range files {
		raw, err := os.ReadFile(file.In)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		out, err := feat.Transform(file.Path, raw)
		if err != nil {
			return err
		}
		if err := os.WriteFile(file.Out, out, 0o600); err != nil {
			return err
		}
	}
	return nil
}

func normalizeUnits(in []adapters.Unit, tetherUnits map[string]bool) ([]adapters.Unit, error) {
	out := append([]adapters.Unit{}, in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Plugin != out[j].Plugin {
			return out[i].Plugin < out[j].Plugin
		}
		return out[i].ID < out[j].ID
	})
	seenUnit := map[string]bool{}
	fileOwner := map[string]string{}
	for i := range out {
		u := &out[i]
		if !pluginIDPat.MatchString(u.Plugin) || !unitIDPat.MatchString(u.ID) {
			return nil, fmt.Errorf("cursor adapter: patch unit %s/%s is not a valid id", u.Plugin, u.ID)
		}
		if u.Plugin == adapters.FeaturePlugin && !tetherUnits[u.ID] {
			return nil, fmt.Errorf("cursor adapter: plugin id %s is reserved", adapters.FeaturePlugin)
		}
		key := u.Plugin + "/" + u.ID
		if seenUnit[key] {
			return nil, fmt.Errorf("cursor adapter: patch unit %s is repeated", key)
		}
		seenUnit[key] = true
		if len(u.Files) == 0 || len(u.Files) > 8 {
			return nil, fmt.Errorf("cursor adapter: patch unit %s needs 1 to 8 files", key)
		}
		seenFile := map[string]bool{}
		files := make([]string, 0, len(u.Files))
		for _, f := range u.Files {
			rel, err := cleanAppRel(f)
			if err != nil {
				return nil, err
			}
			if adapters.TetherFile(rel) {
				return nil, fmt.Errorf("cursor adapter: %s is written by tether", rel)
			}
			if seenFile[rel] {
				return nil, fmt.Errorf("cursor adapter: patch unit %s names %s twice", key, rel)
			}
			seenFile[rel] = true
			if prev, ok := fileOwner[rel]; ok {
				prevPlugin, _, _ := strings.Cut(prev, "/")
				if prevPlugin != u.Plugin {
					return nil, fmt.Errorf("cursor adapter: %s is named by %s and %s; nothing written", rel, prev, key)
				}
			}
			fileOwner[rel] = key
			files = append(files, rel)
		}
		u.Files = files
	}
	return out, nil
}

func cleanAppRel(p string) (string, error) {
	if p == "" {
		return "", errors.New("cursor adapter: empty patch path")
	}
	slash := filepath.ToSlash(p)
	if strings.HasPrefix(slash, "/") || strings.Contains(slash, ":") {
		return "", fmt.Errorf("cursor adapter: %s is not inside resources/app", slash)
	}
	parts := strings.Split(slash, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", fmt.Errorf("cursor adapter: %s is not inside resources/app", slash)
		}
	}
	return path.Join(parts...), nil
}

// gather reads every original. Files already in the backup come from there.
// A file that is not backed up yet is checked for a foreign marker and, when
// product.json lists it, for the checksum, and is only then accepted.
func (in *Installer) gather(p product, man manifest, manOK bool, units []adapters.Unit, optional map[string]os.FileMode) (map[string]*original, error) {
	rels := map[string]bool{}
	for _, rel := range managed {
		rels[rel] = true
	}
	if manOK {
		for _, f := range man.Files {
			rels[f.Rel] = true
		}
	}
	for _, u := range units {
		for _, f := range u.Files {
			rels[f] = true
		}
	}
	out := map[string]*original{}
	order := make([]string, 0, len(rels))
	for rel := range rels {
		order = append(order, rel)
	}
	sort.Strings(order)
	for _, rel := range order {
		if manOK {
			if bf, ok := manifestFile(man, rel); ok {
				o, err := in.originalFromBackup(bf)
				if err != nil {
					return out, err
				}
				if err := in.changedElsewhere(bf); err != nil {
					return out, err
				}
				out[rel] = o
				continue
			}
		}
		o, err := in.originalFromDisk(rel, p, optional)
		if err != nil {
			return out, err
		}
		out[rel] = o
	}
	return out, nil
}

func manifestFile(m manifest, rel string) (backedFile, bool) {
	for _, f := range m.Files {
		if f.Rel == rel {
			return f, true
		}
	}
	return backedFile{}, false
}

func (in *Installer) originalFromBackup(bf backedFile) (*original, error) {
	o := &original{rel: bf.Rel, existed: bf.Existed, mode: bf.Mode}
	if !bf.Existed {
		return o, nil
	}
	raw, err := os.ReadFile(filepath.Join(in.backup, filepath.FromSlash(bf.Rel)))
	if err != nil {
		return nil, fmt.Errorf("cursor adapter: backup of %s: %w", bf.Rel, err)
	}
	sum := sha256.Sum256(raw)
	if hex.EncodeToString(sum[:]) != bf.SHA256 {
		return nil, fmt.Errorf("cursor adapter: backup of %s is damaged", bf.Rel)
	}
	o.data = raw
	return o, nil
}

// changedElsewhere refuses a patch-unit file that is neither what tether
// last wrote (or set out to write, in a rebuild that did not finish) nor
// its original: another tool rewrote it since, and replaying
// the original over it would silently drop that tool's change. Tether's own
// three files are not held to this: workbench.html and the bridge script are
// tether's to rewrite, and product.json is edited entry by entry.
func (in *Installer) changedElsewhere(bf backedFile) error {
	if adapters.TetherFile(bf.Rel) {
		return nil
	}
	f, err := os.Open(in.path(bf.Rel))
	if errors.Is(err, os.ErrNotExist) {
		if !bf.Existed {
			return nil
		}
		return fmt.Errorf("cursor adapter: %s is missing; nothing written", bf.Rel)
	}
	if err != nil {
		return fmt.Errorf("cursor adapter: %s: %w", bf.Rel, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, io.LimitReader(f, maxPatchFile+1)); err != nil {
		return fmt.Errorf("cursor adapter: %s: %w", bf.Rel, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	if sum == bf.SHA256 && bf.Existed || sum == bf.Written && bf.Written != "" || sum == bf.Pending && bf.Pending != "" {
		return nil
	}
	return fmt.Errorf("cursor adapter: %s was changed by something else since tether wrote it; nothing written", bf.Rel)
}

func (in *Installer) originalFromDisk(rel string, p product, optional map[string]os.FileMode) (*original, error) {
	src := in.path(rel)
	fi, err := os.Lstat(src)
	if errors.Is(err, os.ErrNotExist) {
		if rel == scriptRel {
			return &original{rel: rel}, nil
		}
		if mode, ok := optional[rel]; ok {
			if mode == 0 {
				mode = 0o600
			}
			return &original{rel: rel, mode: mode}, nil
		}
		return nil, fmt.Errorf("cursor adapter: %s is missing; nothing written", rel)
	}
	if _, ok := optional[rel]; ok {
		return nil, fmt.Errorf("cursor adapter: %s exists and is not a tether original; nothing written", rel)
	}
	if err != nil {
		return nil, fmt.Errorf("cursor adapter: %s: %w", rel, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("cursor adapter: %s is not a regular file; nothing written", rel)
	}
	if !adapters.TetherFile(rel) && fi.Size() > maxPatchFile {
		return nil, fmt.Errorf("cursor adapter: %s exceeds 64 MiB; nothing written", rel)
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		return nil, fmt.Errorf("cursor adapter: %s: %w", rel, err)
	}
	if !adapters.TetherFile(rel) && int64(len(raw)) > maxPatchFile {
		return nil, fmt.Errorf("cursor adapter: %s exceeds 64 MiB; nothing written", rel)
	}
	if foreign(raw) {
		return nil, fmt.Errorf("cursor adapter: %s contains a foreign marker; nothing written", rel)
	}
	if key, ok := checksumKey(rel); ok {
		if want, listed := p.Checksums[key]; listed && checksum(raw) != want {
			return nil, fmt.Errorf("cursor adapter: %s does not match product.json; nothing written", rel)
		}
	}
	return &original{rel: rel, data: raw, existed: true, mode: fi.Mode().Perm(), fresh: true}, nil
}

func foreign(b []byte) bool {
	for _, m := range adapters.ForeignMarkers {
		if bytes.Contains(b, []byte(m)) {
			return true
		}
	}
	return false
}

func checksumKey(rel string) (string, bool) {
	if !strings.HasPrefix(rel, "out/") {
		return "", false
	}
	return strings.TrimPrefix(rel, "out/"), true
}

func (in *Installer) persistFresh(originals map[string]*original) error {
	for _, o := range originals {
		if !o.fresh || !o.existed {
			continue
		}
		if err := fsutil.WriteFileAtomic(filepath.Join(in.backup, filepath.FromSlash(o.rel)), o.data, 0o600); err != nil {
			return fmt.Errorf("cursor adapter: backup %s: %w", o.rel, err)
		}
	}
	return nil
}

func (in *Installer) discardFresh(originals map[string]*original, dropDir bool) {
	for _, o := range originals {
		if o != nil && o.fresh {
			_ = os.Remove(filepath.Join(in.backup, filepath.FromSlash(o.rel)))
		}
	}
	if dropDir {
		_ = os.RemoveAll(in.backup)
	}
}

// compose is every file's wanted bytes. currentProduct is product.json as it
// is on disk now: only the checksum entries of the files tether writes are
// set in it, so an entry another tool keeps for its own file stays.
func (in *Installer) compose(ctx context.Context, opt adapters.RebuildOptions, originals map[string]*original, units []adapters.Unit, man manifest, currentProduct []byte) (map[string][]byte, error) {
	htmlOrig := originals[htmlRel]
	prodOrig := originals[adapters.ProductJSON]
	if htmlOrig == nil || !htmlOrig.existed || prodOrig == nil || !prodOrig.existed {
		return nil, errors.New("cursor adapter: workbench.html or product.json has no original")
	}
	ao := adapters.ApplyOptions{BridgeURL: opt.BridgeURL, Key: opt.Key}
	// The bridge dials only when this rebuild is actually writing token-deliver
	// and molten-login has a key. A fixture feature of the same name that does
	// not bind a key leaves the gate off.
	if opt.MoltenURL != "" && len(opt.MoltenKey) == 32 {
		for _, u := range units {
			if u.Plugin == adapters.FeaturePlugin && u.ID == "token-deliver" {
				ao.TokenDeliver = true
				ao.MoltenLoginURL = opt.MoltenURL
				ao.MoltenLoginKey = append([]byte(nil), opt.MoltenKey...)
				break
			}
		}
	}
	script, err := render(ao)
	if err != nil {
		return nil, err
	}
	html, err := withTag(htmlOrig.data, tagFor(script))
	if err != nil {
		return nil, err
	}
	content := map[string][]byte{
		htmlRel:              html,
		scriptRel:            script,
		adapters.ProductJSON: append([]byte(nil), prodOrig.data...),
	}
	for rel, o := range originals {
		if _, ok := content[rel]; ok || o == nil || !o.existed {
			continue
		}
		content[rel] = append([]byte(nil), o.data...)
	}
	applied := map[string]bool{}
	for _, id := range man.Units {
		applied[id] = true
	}
	for _, u := range units {
		base := map[string][]byte{}
		for _, rel := range u.Files {
			base[rel] = append([]byte(nil), content[rel]...)
		}
		out, err := in.runUnit(ctx, opt, u, base, !applied[u.Plugin+"/"+u.ID])
		if err != nil {
			return nil, err
		}
		for rel, b := range out {
			content[rel] = b
		}
	}
	prod, err := retargetChecksums(currentProduct, content)
	if err != nil {
		return nil, err
	}
	content[adapters.ProductJSON] = prod
	return content, nil
}

// retargetChecksums sets, in product.json as it is now, the checksum of
// every file in content that product.json lists: the new one for a file
// tether changes, the original's for a file a dropped unit gave back. Every
// other entry and byte is left as it is.
func retargetChecksums(current []byte, content map[string][]byte) ([]byte, error) {
	var base product
	if err := json.Unmarshal(current, &base); err != nil {
		return nil, fmt.Errorf("cursor adapter: product.json: %w", err)
	}
	if _, listed := base.Checksums[htmlKey]; !listed {
		return nil, errors.New("cursor adapter: product.json has no checksum entry for workbench.html")
	}
	rels := make([]string, 0, len(content))
	for rel := range content {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	prod := current
	for _, rel := range rels {
		if rel == adapters.ProductJSON {
			continue
		}
		key, ok := checksumKey(rel)
		if !ok {
			continue
		}
		if _, listed := base.Checksums[key]; !listed {
			continue
		}
		var err error
		prod, err = spliceChecksum(prod, key, checksum(content[rel]))
		if err != nil {
			return nil, err
		}
	}
	return prod, nil
}

func spliceChecksum(raw []byte, key, sum string) ([]byte, error) {
	re := regexp.MustCompile(`("` + regexp.QuoteMeta(key) + `"\s*:\s*")([A-Za-z0-9+/]+)(")`)
	m := re.FindAllSubmatchIndex(raw, -1)
	if len(m) != 1 {
		return nil, fmt.Errorf("cursor adapter: product.json checksum entry for %s not found exactly once", key)
	}
	if string(raw[m[0][4]:m[0][5]]) == sum {
		return raw, nil
	}
	var b bytes.Buffer
	b.Write(raw[:m[0][4]])
	b.WriteString(sum)
	b.Write(raw[m[0][5]:])
	return b.Bytes(), nil
}

func (in *Installer) runUnit(ctx context.Context, opt adapters.RebuildOptions, u adapters.Unit, base map[string][]byte, prove bool) (map[string][]byte, error) {
	id := u.Plugin + "/" + u.ID
	once, err := in.oneTransform(ctx, opt, u, base)
	if err != nil {
		return nil, err
	}
	if !prove {
		return once, nil
	}
	twice, err := in.oneTransform(ctx, opt, u, base)
	if err != nil {
		return nil, err
	}
	if len(once) != len(twice) {
		return nil, fmt.Errorf("cursor adapter: patch unit %s is not deterministic", id)
	}
	for rel, b := range once {
		if !bytes.Equal(b, twice[rel]) {
			return nil, fmt.Errorf("cursor adapter: patch unit %s is not deterministic", id)
		}
	}
	return once, nil
}

func (in *Installer) oneTransform(ctx context.Context, opt adapters.RebuildOptions, u adapters.Unit, base map[string][]byte) (map[string][]byte, error) {
	id := u.Plugin + "/" + u.ID
	parent := filepath.Join(opt.StateDir, u.Plugin)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, fmt.Errorf("cursor adapter: %s", id)
	}
	dir, err := os.MkdirTemp(parent, "transform-")
	if err != nil {
		return nil, fmt.Errorf("cursor adapter: %s", id)
	}
	defer os.RemoveAll(dir)
	inDir := filepath.Join(dir, "in")
	outDir := filepath.Join(dir, "out")
	files := make([]adapters.TransformFile, 0, len(u.Files))
	for _, rel := range u.Files {
		inPath := filepath.Join(inDir, filepath.FromSlash(rel))
		outPath := filepath.Join(outDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(inPath), 0o700); err != nil {
			return nil, fmt.Errorf("cursor adapter: %s", id)
		}
		if err := os.MkdirAll(filepath.Dir(outPath), 0o700); err != nil {
			return nil, fmt.Errorf("cursor adapter: %s", id)
		}
		if err := os.WriteFile(inPath, base[rel], 0o600); err != nil {
			return nil, fmt.Errorf("cursor adapter: %s", id)
		}
		files = append(files, adapters.TransformFile{Path: rel, In: inPath, Out: outPath})
	}
	tctx, cancel := context.WithTimeout(ctx, transformTimeout)
	defer cancel()
	err = in.dispatchTransform(tctx, opt, u, files)
	if err != nil {
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			return nil, fmt.Errorf("cursor adapter: patch unit %s timed out", id)
		}
		return nil, fmt.Errorf("cursor adapter: patch unit %s: %s", id, shortText(err.Error()))
	}
	out := map[string][]byte{}
	for _, f := range files {
		b, err := readLimited(f.Out)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("cursor adapter: patch unit %s did not write %s", id, f.Path)
			}
			if errors.Is(err, errTooBig) {
				return nil, fmt.Errorf("cursor adapter: %s exceeds 64 MiB; nothing written", f.Path)
			}
			return nil, fmt.Errorf("cursor adapter: patch unit %s did not write %s", id, f.Path)
		}
		out[f.Path] = b
	}
	return out, nil
}

var errTooBig = errors.New("too big")

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxPatchFile+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > maxPatchFile {
		return nil, errTooBig
	}
	return b, nil
}

func shortText(s string) string {
	s = strings.Map(func(r rune) rune {
		if r < 32 || r == 127 {
			return ' '
		}
		return r
	}, s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}

func (in *Installer) commit(content map[string][]byte, originals map[string]*original) ([]string, []writtenSnap, error) {
	rels := make([]string, 0, len(content))
	for rel := range content {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	var wrote []string
	var snaps []writtenSnap
	for _, rel := range rels {
		if in.faultRel != "" && rel == in.faultRel {
			return wrote, snaps, fmt.Errorf("cursor adapter: fault %s", rel)
		}
		desired := content[rel]
		mode := os.FileMode(0o644)
		if o := originals[rel]; o != nil && o.mode != 0 {
			mode = o.mode
		}
		if m, ok := in.newModes[rel]; ok && m != 0 {
			mode = m
		}
		if rel == scriptRel {
			mode = scriptMode
		}
		path := in.path(rel)
		parentBefore := os.FileMode(0o700)
		parentKnown := false
		checkNew := false
		if _, ok := in.newModes[rel]; ok {
			checkNew = true
			if fi, err := os.Stat(filepath.Dir(path)); err == nil {
				parentBefore = fi.Mode().Perm()
				parentKnown = true
			}
		}
		prev, rerr := os.ReadFile(path)
		existed := rerr == nil
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return wrote, snaps, fmt.Errorf("cursor adapter: %s: %w", rel, rerr)
		}
		if existed && bytes.Equal(prev, desired) && modeKept(path, mode) {
			continue
		}
		if err := in.writeMode(rel, desired, mode); err != nil {
			return wrote, snaps, err
		}
		back, err := os.ReadFile(path)
		snap := writtenSnap{rel: rel, prev: prev, existed: existed, mode: mode}
		if checkNew && parentKnown {
			snap.parent = filepath.Dir(path)
			snap.parentMode = parentBefore
			snap.restoreParent = true
		}
		snaps = append(snaps, snap)
		wrote = append(wrote, rel)
		if err != nil || !bytes.Equal(back, desired) {
			return wrote, snaps, fmt.Errorf("cursor adapter: %s read-back mismatch", rel)
		}
		if checkNew && in.afterNewFile != nil {
			in.afterNewFile(rel, path)
		}
		if checkNew && runtime.GOOS != "windows" {
			fi, serr := os.Stat(path)
			parent, perr := os.Stat(filepath.Dir(path))
			wider := perr == nil && widerPerm(parentBefore, parent.Mode())
			if serr != nil || fi.Mode().Perm() != mode.Perm() || wider {
				return wrote, snaps, fmt.Errorf("cursor adapter: %s mode is not %04o or its parent grew wider; nothing written", rel, mode.Perm())
			}
		}
	}
	for _, rel := range relsOf(originals) {
		o := originals[rel]
		if o == nil || o.existed {
			continue
		}
		if _, ok := content[rel]; ok {
			continue
		}
		path := in.path(rel)
		prev, rerr := os.ReadFile(path)
		if errors.Is(rerr, os.ErrNotExist) {
			continue
		}
		if rerr != nil {
			return wrote, snaps, fmt.Errorf("cursor adapter: %s: %w", rel, rerr)
		}
		if err := os.Remove(path); err != nil {
			return wrote, snaps, fmt.Errorf("cursor adapter: remove %s: %w", rel, err)
		}
		mode := o.mode
		if mode == 0 {
			mode = 0o600
		}
		snaps = append(snaps, writtenSnap{rel: rel, prev: prev, existed: true, mode: mode})
		wrote = append(wrote, rel)
	}
	return wrote, snaps, nil
}

func widerPerm(before, after os.FileMode) bool {
	return (after.Perm()&0o077)&^(before.Perm()&0o077) != 0
}

func relsOf(originals map[string]*original) []string {
	rels := make([]string, 0, len(originals))
	for rel := range originals {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	return rels
}

func modeKept(path string, mode os.FileMode) bool {
	if runtime.GOOS == "windows" {
		return true
	}
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().Perm() == mode.Perm()
}

func (in *Installer) rollback(snaps []writtenSnap) {
	for i := len(snaps) - 1; i >= 0; i-- {
		s := snaps[i]
		if s.restoreParent && runtime.GOOS != "windows" {
			_ = os.Chmod(s.parent, s.parentMode)
		}
		if !s.existed {
			_ = os.Remove(in.path(s.rel))
			continue
		}
		mode := s.mode
		if mode == 0 {
			mode = 0o644
		}
		_ = in.writeMode(s.rel, s.prev, mode)
	}
}

// lastWritten is what a manifest records as written, by file.
func lastWritten(m manifest) map[string]string {
	out := make(map[string]string, len(m.Files))
	for _, f := range m.Files {
		if f.Written != "" {
			out[f.Rel] = f.Written
		}
	}
	return out
}

func hashesOf(content map[string][]byte) map[string]string {
	out := make(map[string]string, len(content))
	for rel, body := range content {
		sum := sha256.Sum256(body)
		out[rel] = hex.EncodeToString(sum[:])
	}
	return out
}

func unitIDs(units []adapters.Unit) []string {
	out := make([]string, 0, len(units))
	for _, u := range units {
		out = append(out, u.Plugin+"/"+u.ID)
	}
	return out
}

// saveManifest records the originals, what is written and what a rebuild in
// progress set out to write (a hash per file), and the units applied.
func (in *Installer) saveManifest(version string, originals map[string]*original, written, pending map[string]string, units []string, prev manifest, had bool) error {
	created := time.Now().UTC()
	if had && !prev.Created.IsZero() {
		created = prev.Created
	}
	m := manifest{Version: version, App: in.app, Created: created}
	rels := make([]string, 0, len(originals))
	for rel := range originals {
		rels = append(rels, rel)
	}
	sort.Strings(rels)
	// Keep tether's three files first, in the historical order, then the rest.
	ordered := make([]string, 0, len(rels))
	seen := map[string]bool{}
	for _, rel := range managed {
		if _, ok := originals[rel]; ok {
			ordered = append(ordered, rel)
			seen[rel] = true
		}
	}
	for _, rel := range rels {
		if !seen[rel] {
			ordered = append(ordered, rel)
		}
	}
	for _, rel := range ordered {
		o := originals[rel]
		bf := backedFile{Rel: rel, Existed: o.existed, Mode: o.mode}
		if o.existed {
			sum := sha256.Sum256(o.data)
			bf.SHA256 = hex.EncodeToString(sum[:])
		}
		bf.Written = written[rel]
		if p := pending[rel]; p != bf.Written {
			bf.Pending = p
		}
		m.Files = append(m.Files, bf)
	}
	m.Units = append(m.Units, units...)
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	if err := fsutil.WriteFileAtomic(filepath.Join(in.backup, manifestName), raw, 0o600); err != nil {
		return fmt.Errorf("cursor adapter: backup manifest: %w", err)
	}
	return nil
}
