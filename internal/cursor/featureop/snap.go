package featureop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// errLinkEscape means a symbolic link is absolute or resolves outside the
// bundle. Nothing is written through it.
var errLinkEscape = errors.New("featureop: symlink escapes the bundle")

// Snap is a copy of a bundle, and of the files outside it that the same
// write changes, taken before the write. dir is the 0700 container, on the
// same volume as the bundle, and tree is the bundle copy.
type Snap struct {
	root  string
	dir   string
	tree  string
	sides []side
}

// side is one path outside the bundle kept in the snapshot: a file or a
// directory, or a note that it did not exist. Tree names its copy in the
// container.
type side struct {
	Path   string `json:"path"`
	Tree   string `json:"tree,omitempty"`
	Dir    bool   `json:"dir,omitempty"`
	Absent bool   `json:"absent,omitempty"`
}

// Take snapshots root and each side path. The container is a hidden 0700
// directory beside the bundle so a clone stays on the same volume. alt is
// used only when it is on that volume and the parent directory cannot hold
// the snapshot. Symbolic links are kept as links. An absolute link, or one
// whose lexical target leaves root, is refused before the snapshot is
// written. A side must lie outside the bundle and must not hold the
// container; a side that is a symbolic link is refused. A side that does
// not exist is recorded as absent and is deleted again on restore.
func Take(root, alt string, sides ...string) (*Snap, error) {
	if root == "" {
		return nil, fmt.Errorf("featureop: snapshot: empty bundle")
	}
	paths, err := cleanSides(root, sides)
	if err != nil {
		return nil, fmt.Errorf("featureop: snapshot: %w", err)
	}
	if err := checkLinks(root); err != nil {
		return nil, fmt.Errorf("featureop: snapshot: %w", err)
	}
	dir, err := snapDir(root, alt)
	if err != nil {
		return nil, fmt.Errorf("featureop: snapshot: %w", err)
	}
	fail := func(err error) (*Snap, error) {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("featureop: snapshot: %w", err)
	}
	for _, p := range paths {
		if !pathEscapes(p, dir) {
			return fail(fmt.Errorf("%s holds the snapshot", p))
		}
	}
	tree := filepath.Join(dir, "bundle")
	if err := cloneOrCopy(root, tree); err != nil {
		return fail(err)
	}
	kept := make([]side, 0, len(paths))
	for i, p := range paths {
		sd, err := takeSide(dir, fmt.Sprintf("side-%d", i), p)
		if err != nil {
			return fail(err)
		}
		kept = append(kept, sd)
	}
	raw, err := json.Marshal(kept)
	if err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapSidesName), raw, 0o600); err != nil {
		return fail(err)
	}
	if err := os.WriteFile(filepath.Join(dir, snapOwnerName), []byte(bundleKey(root)), 0o600); err != nil {
		return fail(err)
	}
	return &Snap{root: root, dir: dir, tree: tree, sides: kept}, nil
}

// cleanSides makes each side absolute and refuses one inside the bundle or
// one that holds it.
func cleanSides(root string, sides []string) ([]string, error) {
	out := make([]string, 0, len(sides))
	seen := map[string]bool{}
	for _, s := range sides {
		if s == "" {
			continue
		}
		abs, err := filepath.Abs(s)
		if err != nil {
			return nil, err
		}
		abs = filepath.Clean(abs)
		if !pathEscapes(root, abs) || !pathEscapes(abs, root) {
			return nil, fmt.Errorf("%s overlaps the bundle", abs)
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		out = append(out, abs)
	}
	return out, nil
}

func takeSide(dir, name, path string) (side, error) {
	fi, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return side{Path: path, Absent: true}, nil
	}
	if err != nil {
		return side{}, err
	}
	dst := filepath.Join(dir, name)
	switch {
	case fi.Mode()&os.ModeSymlink != 0:
		return side{}, fmt.Errorf("%s: %w", path, errLinkEscape)
	case fi.IsDir():
		if err := checkLinks(path); err != nil {
			return side{}, fmt.Errorf("%s: %w", path, err)
		}
		if err := cloneOrCopy(path, dst); err != nil {
			return side{}, err
		}
		return side{Path: path, Tree: name, Dir: true}, nil
	case fi.Mode().IsRegular():
		if err := copyFile(path, dst, permOf(fi)); err != nil {
			return side{}, err
		}
		return side{Path: path, Tree: name}, nil
	default:
		return side{}, fmt.Errorf("%s is not a regular file or directory", path)
	}
}

// snapOwnerName sits in the snapshot container, not in the copied bundle,
// and names the bundle this snapshot belongs to. Take writes it last, so a
// container without it is not a complete snapshot.
const snapOwnerName = "tether-snap-owner"

// snapSidesName lists the side paths kept beside the bundle copy.
const snapSidesName = "tether-snap-sides"

// SnapCommittedName sits beside the owner marker. Recover deletes a
// snapshot that has it and does not copy those bytes back.
const SnapCommittedName = "tether-snap-committed"

func markCommitted(dir string) error {
	if dir == "" {
		return errors.New("featureop: snapshot missing")
	}
	return os.WriteFile(filepath.Join(dir, SnapCommittedName), []byte("committed\n"), 0o600)
}

// Recover restores snapshots left beside bundle or in snapDir, with their
// side paths, then deletes each one it restores. A snapshot with the
// committed marker is deleted and not restored. A directory without this
// bundle's marker is left in place. A restore that stops halfway keeps
// that snapshot. sides are the side paths a snapshot may name; one that
// names any other path is left in place and reported. snapDir may be empty.
// A missing scan directory is not an error. While another write holds the
// bundle lock its snapshot is in use, and Recover does nothing.
func Recover(bundle, snapDir string, sides ...string) error {
	if bundle == "" {
		return nil
	}
	release, held, err := tryLockBundle(bundle, snapDir)
	if err != nil {
		return err
	}
	if held {
		return nil
	}
	defer release()
	return recoverLocked(bundle, snapDir, sides)
}

// lstatCommitted is os.Lstat. Tests replace it.
var lstatCommitted = os.Lstat

// ErrSnapUnknown marks a snapshot of this bundle whose side list Recover
// cannot use: a path no writer of this install keeps, or a list it cannot
// read. It is never restored, so it is left in place, named by its
// absolute path, and a write may go on past it.
var ErrSnapUnknown = errors.New("featureop: snapshot left in place, its side list is not this install's")

// OnlyUnknown reports whether every error joined in err is ErrSnapUnknown:
// Recover left only snapshots it cannot use, and a write may go on.
func OnlyUnknown(err error) bool { return onlyUnknown(err) }

// onlyUnknown reports whether every error joined in err is ErrSnapUnknown.
func onlyUnknown(err error) bool {
	if err == nil {
		return true
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			if !onlyUnknown(e) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, ErrSnapUnknown)
}

func recoverLocked(bundle, snapDir string, sides []string) error {
	if bundle == "" {
		return nil
	}
	allowed := map[string]bool{}
	for _, s := range sides {
		if abs, err := filepath.Abs(s); err == nil {
			allowed[filepath.Clean(abs)] = true
		}
	}
	var joined error
	seen := map[string]bool{}
	for _, dir := range []string{filepath.Dir(bundle), snapDir} {
		if dir == "" {
			continue
		}
		abs, err := filepath.Abs(dir)
		if err != nil {
			abs = dir
		}
		if seen[abs] {
			continue
		}
		seen[abs] = true
		if err := recoverIn(bundle, dir, allowed); err != nil {
			joined = errors.Join(joined, err)
		}
	}
	return joined
}

func recoverIn(bundle, dir string, allowed map[string]bool) error {
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	want := bundleKey(bundle)
	var joined error
	for _, e := range ents {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			continue
		}
		snapDir := filepath.Join(dir, e.Name())
		raw, rerr := os.ReadFile(filepath.Join(snapDir, snapOwnerName))
		if rerr != nil || string(raw) != want {
			continue
		}
		_, cerr := lstatCommitted(filepath.Join(snapDir, SnapCommittedName))
		switch {
		case cerr == nil:
			if rerr := os.RemoveAll(snapDir); rerr != nil {
				joined = errors.Join(joined, rerr)
			}
			continue
		case !os.IsNotExist(cerr):
			joined = errors.Join(joined, fmt.Errorf("featureop: snapshot %s left in place: %w", e.Name(), cerr))
			continue
		}
		kept, readable, serr := readSides(snapDir, allowed)
		if serr != nil {
			where := snapDir
			if abs, aerr := filepath.Abs(snapDir); aerr == nil {
				where = abs
			}
			if !readable {
				joined = errors.Join(joined, fmt.Errorf("featureop: snapshot %s left in place: %w", where, serr))
			} else {
				joined = errors.Join(joined, fmt.Errorf("%w: %s: %v", ErrSnapUnknown, where, serr))
			}
			continue
		}
		s := &Snap{root: bundle, dir: snapDir, tree: filepath.Join(snapDir, "bundle"), sides: kept}
		if rerr := s.Restore(); rerr != nil {
			joined = errors.Join(joined, rerr)
		}
	}
	return joined
}

// readSides reads the side list of a snapshot. A snapshot without one has
// no sides. Every path must be one the caller allows, and every copy must
// be a plain name inside the container. readable is false when the list
// could not be read at all, which may pass; a list that was read and is
// not valid stays that way.
func readSides(dir string, allowed map[string]bool) (kept []side, readable bool, err error) {
	raw, err := os.ReadFile(filepath.Join(dir, snapSidesName))
	if os.IsNotExist(err) {
		return nil, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(raw, &kept); err != nil {
		return nil, true, fmt.Errorf("side list: %w", err)
	}
	for _, sd := range kept {
		if !filepath.IsAbs(sd.Path) || filepath.Clean(sd.Path) != sd.Path || !allowed[sd.Path] {
			return nil, true, fmt.Errorf("side %s is not one this write keeps", sd.Path)
		}
		if sd.Absent {
			continue
		}
		if sd.Tree == "" || sd.Tree != filepath.Base(sd.Tree) || !strings.HasPrefix(sd.Tree, "side-") {
			return nil, true, fmt.Errorf("side copy %q", sd.Tree)
		}
	}
	return kept, true, nil
}

func bundleKey(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		return path
	}
	ev, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs
	}
	return ev
}

// Restore puts the bundle and every side back and deletes files the write
// added. The snapshot directory is removed only after all of that
// succeeds. A symlink is recreated with its original target. Restore does
// not follow a symlink out of the bundle or out of a side directory.
func (s *Snap) Restore() error {
	if s == nil || s.tree == "" {
		return nil
	}
	if err := restoreTree(s.root, s.tree); err != nil {
		return fmt.Errorf("featureop: restore: %w", err)
	}
	for _, sd := range s.sides {
		if err := restoreSide(s.dir, sd); err != nil {
			return fmt.Errorf("featureop: restore: %w", err)
		}
	}
	if err := os.RemoveAll(s.dir); err != nil {
		return fmt.Errorf("featureop: restore: %w", err)
	}
	return nil
}

// restoreTree makes root hold exactly what tree holds.
func restoreTree(root, tree string) error {
	have := map[string]bool{}
	err := filepath.WalkDir(tree, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tree, p)
		if err != nil {
			return err
		}
		dest := root
		if rel != "." {
			dest = filepath.Join(root, rel)
		}
		if pathEscapes(root, dest) {
			return errLinkEscape
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		have[rel] = true
		mode := permOf(info)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			return restoreLink(root, dest, p, rel == ".")
		case d.IsDir():
			return restoreDir(dest, mode, rel == ".")
		default:
			return restoreFile(root, dest, p, mode)
		}
	})
	if err != nil {
		return err
	}
	return removeExtras(root, have)
}

// restoreSide puts one side path back: deleted when it was absent, the
// directory tree or the file otherwise. A symlink found in its place is
// replaced, not followed.
func restoreSide(dir string, sd side) error {
	if sd.Absent {
		return removeNode(sd.Path)
	}
	src := filepath.Join(dir, sd.Tree)
	parent := filepath.Dir(sd.Path)
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return err
	}
	if !sd.Dir {
		info, err := os.Lstat(src)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("side copy of %s is not a file", sd.Path)
		}
		return restoreFile(parent, sd.Path, src, permOf(info))
	}
	fi, err := os.Lstat(sd.Path)
	if err == nil && (fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir()) {
		if err := removeNode(sd.Path); err != nil {
			return err
		}
		err = os.ErrNotExist
	}
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Mkdir(sd.Path, 0o700); err != nil {
			return err
		}
	}
	return restoreTree(sd.Path, src)
}

func snapDir(root, alt string) (string, error) {
	dir, err := os.MkdirTemp(filepath.Dir(root), ".tether-bundle-snap-")
	if err == nil {
		return finishSnap(dir)
	}
	first := err
	if alt == "" || !sameVolume(root, alt) {
		return "", first
	}
	if err := os.MkdirAll(alt, 0o700); err != nil {
		return "", first
	}
	dir, err = os.MkdirTemp(alt, ".tether-bundle-snap-")
	if err != nil {
		return "", first
	}
	return finishSnap(dir)
}

func finishSnap(dir string) (string, error) {
	if err := os.Chmod(dir, 0o700); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}

func sameVolume(root, alt string) bool {
	if sameDevice(root, alt) {
		return true
	}
	parent := filepath.Dir(alt)
	if parent == alt {
		return false
	}
	return sameDevice(root, parent)
}

func cloneOrCopy(src, dst string) error {
	if err := cloneFile(src, dst); err == nil {
		return nil
	}
	_ = os.RemoveAll(dst)
	return copyTree(src, dst)
}

func checkLinks(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink == 0 {
			return nil
		}
		target, err := os.Readlink(p)
		if err != nil {
			return err
		}
		if linkEscapes(root, p, target) {
			return errLinkEscape
		}
		return nil
	})
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		out := dst
		if rel != "." {
			out = filepath.Join(dst, rel)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		mode := permOf(info)
		switch {
		case d.Type()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if linkEscapes(src, p, target) {
				return errLinkEscape
			}
			return os.Symlink(target, out)
		case d.IsDir():
			if err := os.Mkdir(out, mode); err != nil {
				return err
			}
			return os.Chmod(out, mode)
		default:
			return copyFile(p, out, mode)
		}
	})
}

func copyFile(src, dst string, mode os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, cerr := io.Copy(out, in)
	closeErr := out.Close()
	if cerr != nil {
		return cerr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Chmod(dst, mode)
}

func restoreLink(root, dest, src string, isRoot bool) error {
	if isRoot {
		return errLinkEscape
	}
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if linkEscapes(root, dest, target) {
		return errLinkEscape
	}
	if err := realParents(root, dest); err != nil {
		return err
	}
	if err := removeNode(dest); err != nil {
		return err
	}
	return os.Symlink(target, dest)
}

func restoreDir(dest string, mode os.FileMode, isRoot bool) error {
	if isRoot {
		fi, err := os.Lstat(dest)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return errLinkEscape
		}
		return os.Chmod(dest, mode)
	}
	fi, err := os.Lstat(dest)
	if os.IsNotExist(err) {
		if err := os.Mkdir(dest, mode); err != nil {
			return err
		}
		return os.Chmod(dest, mode)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		if err := removeNode(dest); err != nil {
			return err
		}
		if err := os.Mkdir(dest, mode); err != nil {
			return err
		}
		return os.Chmod(dest, mode)
	}
	return os.Chmod(dest, mode)
}

func restoreFile(root, dest, src string, mode os.FileMode) error {
	if err := realParents(root, dest); err != nil {
		return err
	}
	fi, err := os.Lstat(dest)
	if err == nil && (fi.Mode()&os.ModeSymlink != 0 || fi.IsDir()) {
		if err := removeNode(dest); err != nil {
			return err
		}
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp, err := os.CreateTemp(filepath.Dir(dest), ".snap-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := io.Copy(tmp, in)
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr == nil {
		werr = os.Chmod(name, mode)
	}
	if werr == nil {
		werr = os.Rename(name, dest)
	}
	if werr != nil {
		_ = os.Remove(name)
		return werr
	}
	return nil
}

func removeExtras(root string, have map[string]bool) error {
	var extras []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		if rel == "." || have[rel] {
			return nil
		}
		extras = append(extras, p)
		if d.IsDir() && d.Type()&os.ModeSymlink == 0 {
			return fs.SkipDir
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range extras {
		if err := removeNode(p); err != nil {
			return err
		}
	}
	return nil
}

func removeNode(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if fi.IsDir() && fi.Mode()&os.ModeSymlink == 0 {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

func realParents(root, dest string) error {
	if pathEscapes(root, dest) {
		return errLinkEscape
	}
	parent := filepath.Dir(dest)
	if pathEscapes(root, parent) {
		return errLinkEscape
	}
	rel, err := filepath.Rel(root, parent)
	if err != nil {
		return errLinkEscape
	}
	if rel == "." {
		return nil
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			return errLinkEscape
		}
		cur = filepath.Join(cur, part)
		fi, err := os.Lstat(cur)
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return errLinkEscape
		}
	}
	return nil
}

func permOf(info os.FileInfo) os.FileMode {
	return info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
}

func pathEscapes(root, path string) bool {
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil {
		return true
	}
	return rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func linkEscapes(root, linkPath, target string) bool {
	if target == "" || filepath.IsAbs(target) || filepath.VolumeName(target) != "" {
		return true
	}
	resolved := filepath.Join(filepath.Dir(linkPath), target)
	return pathEscapes(root, resolved)
}
