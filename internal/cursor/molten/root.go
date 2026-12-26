package molten

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/user"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// maxCandidateRoots bounds the daemon roots the exit guard looks in.
const maxCandidateRoots = 64

var (
	// ErrNoRoot: the daemon root does not exist.
	ErrNoRoot = errors.New("molten: no daemon root")
	// ErrBadRoot: the root's name, type, owner or mode is not acceptable.
	ErrBadRoot = errors.New("molten: daemon root refused")
)

// ReasonOf maps a root error to the admission reason it stands for.
func ReasonOf(err error) Reason {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, ErrNoRoot):
		return ReasonDaemonMissing
	}
	return ReasonPeer
}

// HomeDir is the home directory Cursor puts the daemon root under:
// %USERPROFILE% on Windows, $HOME elsewhere (Node's os.homedir()). For
// another platform than this one only the environment can say.
func HomeDir(goos string, getenv func(string) string) (string, error) {
	key := "HOME"
	if goos == "windows" {
		key = "USERPROFILE"
	}
	if v := getenv(key); v != "" {
		return v, nil
	}
	if goos != runtime.GOOS {
		return "", fmt.Errorf("molten: %s is not set", key)
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		return h, nil
	}
	u, err := user.Current()
	if err != nil || u.HomeDir == "" {
		return "", errors.New("molten: no home directory")
	}
	return u.HomeDir, nil
}

// DataFolderSuffix is what the product's dataFolderName adds to the root's
// name: nothing for the default folder, else "-" and the name without the
// default folder's "<name>-" prefix (or a leading dot), each UTF-16 code
// unit outside [A-Za-z0-9._-] replaced by "_".
func DataFolderSuffix(l RootLayout, dataFolderName string) string {
	if dataFolderName == l.DefaultDataFolder {
		return ""
	}
	t := strings.TrimPrefix(dataFolderName, ".")
	if rest, ok := strings.CutPrefix(dataFolderName, l.DefaultDataFolder+"-"); ok {
		t = rest
	}
	if t == "" {
		return ""
	}
	return "-" + jsSanitize(t)
}

// DefaultRoot is the daemon root a Cursor install with this dataFolderName
// uses on the default backend.
func DefaultRoot(goos, home string, l RootLayout, dataFolderName string) string {
	return pathsFor(goos).join(append([]string{home}, l.Base...)...) + DataFolderSuffix(l, dataFolderName)
}

// Address is where the daemon listens: the socket in root, or on Windows
// the named pipe derived from root and the user name.
func (l RootLayout) Address(goos, root, userName string) string {
	if goos == "windows" {
		return PipeName(l.PipePrefix, userName, root, l.PipeHashLen)
	}
	return path.Join(root, l.Socket)
}

// accepts reports whether segs (a path relative to home) lies in one of the
// accepted daemon directory families.
func (l RootLayout) accepts(segs []string, fold bool) bool {
	norm := func(s string) string {
		if fold {
			return strings.ToLower(s)
		}
		return s
	}
	for _, p := range l.Accept {
		if p.Parent == "" {
			if len(segs) >= 1 && strings.HasPrefix(norm(segs[0]), norm(p.Prefix)) {
				return true
			}
			continue
		}
		if len(segs) >= 2 && norm(segs[0]) == norm(p.Parent) && strings.HasPrefix(norm(segs[1]), norm(p.Prefix)) {
			return true
		}
	}
	return false
}

// CheckOverride checks a configured daemon root by its text alone and
// returns it cleaned: absolute, no ".." anywhere (on Windows also no
// segment ending in a dot or space and no colon past the drive), strictly
// under home, and
// inside an accepted daemon directory family (names compare
// case-insensitively on Windows, as Cursor's own check does).
func CheckOverride(goos, home string, l RootLayout, dir string) (string, error) {
	p := pathsFor(goos)
	if dir == "" || strings.ContainsAny(dir, "\x00\r\n") {
		return "", fmt.Errorf("%w: empty or control characters", ErrBadRoot)
	}
	raw := p.slashes(dir)
	for i, seg := range strings.Split(raw, p.sep) {
		if seg == ".." {
			return "", fmt.Errorf("%w: contains ..", ErrBadRoot)
		}
		if p.win && seg != "" && !(i == 0 && len(seg) == 2 && isDriveLetter(seg[0]) && seg[1] == ':') &&
			(strings.ContainsRune(seg, ':') || strings.HasSuffix(seg, ".") || strings.HasSuffix(seg, " ")) {
			// Windows drops trailing dots and spaces (".. " is ".."), and a
			// colon names a stream
			return "", fmt.Errorf("%w: a path segment Windows would rewrite", ErrBadRoot)
		}
	}
	if !p.isAbs(raw) || home == "" {
		return "", fmt.Errorf("%w: not an absolute path", ErrBadRoot)
	}
	clean, h := p.clean(raw), p.clean(p.slashes(home))
	prefix := strings.TrimSuffix(h, p.sep) + p.sep
	if !p.hasPrefix(clean, prefix) || len(clean) == len(prefix) {
		return "", fmt.Errorf("%w: not under the home directory", ErrBadRoot)
	}
	if !l.accepts(strings.Split(clean[len(prefix):], p.sep), p.win) {
		return "", fmt.Errorf("%w: not a daemon directory name", ErrBadRoot)
	}
	return clean, nil
}

// CheckRootDir requires root to be a directory that is not a symlink; on
// Unix it must also belong to this user and give nothing to group or
// others. Windows relies on the profile directory's ACL.
func CheckRootDir(root string) error {
	fi, err := os.Lstat(root)
	if errors.Is(err, os.ErrNotExist) {
		return ErrNoRoot
	}
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadRoot, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("%w: not a directory", ErrBadRoot)
	}
	if runtime.GOOS != "windows" && (!ownedByMe(fi) || fi.Mode().Perm()&0o077 != 0) {
		return fmt.Errorf("%w: owner or mode", ErrBadRoot)
	}
	return nil
}

// RootInput selects the daemon root.
type RootInput struct {
	GOOS           string
	Home           string
	Layout         RootLayout
	DataFolderName string // the installed product's dataFolderName
	Override       string // [cursor] molten_daemon_dir
}

// SelectRoot is the one daemon root node reads and connects to: the
// override when configured, else the install's own root; either must pass
// CheckRootDir. Other roots in the home directory are never chosen.
func SelectRoot(in RootInput) (string, error) {
	root := DefaultRoot(in.GOOS, in.Home, in.Layout, in.DataFolderName)
	if in.Override != "" {
		var err error
		if root, err = CheckOverride(in.GOOS, in.Home, in.Layout, in.Override); err != nil {
			return "", err
		}
	}
	if err := CheckRootDir(root); err != nil {
		return "", err
	}
	return root, nil
}

// CandidateRoots lists every daemon root the exit guard checks: each of
// extra (the selected root and the override) and each directory in an
// accepted family under home, every one followed by the backends below
// it, at most maxCandidateRoots in all. Symlinked directories count: the
// guard only blocks, so wider is safer.
//
// truncated reports that more roots exist than were listed. The guard
// cannot rule a conversation out then: it must treat any conversation it
// does not find in the listed roots as a Molten conversation.
func CandidateRoots(home string, l RootLayout, extra ...string) (roots []string, truncated bool) {
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] {
			return
		}
		if len(roots) == maxCandidateRoots {
			truncated = true
			return
		}
		seen[p] = true
		roots = append(roots, p)
	}
	withBackends := func(root string) {
		add(root)
		for _, b := range subdirs(filepath.Join(root, l.Backends), "") {
			add(b)
		}
	}
	for _, e := range extra {
		if e != "" {
			withBackends(e)
		}
	}
	if home != "" {
		for _, root := range familyDirs(home, l) {
			if truncated {
				break
			}
			withBackends(root)
		}
	}
	return roots, truncated
}

func familyDirs(home string, l RootLayout) []string {
	var out []string
	for _, p := range l.Accept {
		out = append(out, subdirs(filepath.Join(home, p.Parent), p.Prefix)...)
	}
	sort.Strings(out)
	return out
}

// subdirs lists the directories in dir whose names start with prefix.
func subdirs(dir, prefix string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		p := filepath.Join(dir, e.Name())
		if fi, err := os.Stat(p); err == nil && fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

// ProductDataFolder reads dataFolderName from appDir/product.json ("" when
// the key is absent).
func ProductDataFolder(appDir string) (string, error) {
	path := filepath.Join(appDir, "product.json")
	fi, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 4<<20 {
		return "", errors.New("molten: product.json is not a regular file of a sane size")
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	var p struct {
		DataFolderName *string `json:"dataFolderName"`
	}
	if err := json.NewDecoder(io.LimitReader(f, 4<<20)).Decode(&p); err != nil {
		return "", fmt.Errorf("molten: product.json: %w", err)
	}
	if p.DataFolderName == nil {
		return "", nil
	}
	return *p.DataFolderName, nil
}

// pathRules are one platform's path rules, so that paths for Windows can be
// computed (and tested) on any platform. Windows follows Node's path.win32.
type pathRules struct {
	win bool
	sep string
}

func pathsFor(goos string) pathRules {
	if goos == "windows" {
		return pathRules{win: true, sep: `\`}
	}
	return pathRules{sep: "/"}
}

func (p pathRules) slashes(s string) string {
	if p.win {
		return strings.ReplaceAll(s, "/", `\`)
	}
	return s
}

func (p pathRules) join(elem ...string) string {
	if !p.win {
		return path.Join(elem...)
	}
	var parts []string
	for _, e := range elem {
		if e != "" {
			parts = append(parts, e)
		}
	}
	if len(parts) == 0 {
		return "."
	}
	return winNormalize(strings.Join(parts, `\`))
}

func (p pathRules) clean(s string) string {
	if !p.win {
		return path.Clean(s)
	}
	c := winNormalize(s)
	if root := winRootLen(c); len(c) > root {
		c = strings.TrimSuffix(c, `\`)
	}
	return c
}

func (p pathRules) dir(s string) string {
	if !p.win {
		return path.Dir(s)
	}
	c := p.clean(s)
	root := winRootLen(c)
	i := strings.LastIndex(c, `\`)
	switch {
	case i >= root:
		return c[:i]
	case root > 0:
		return c[:root]
	}
	return "."
}

func (p pathRules) isAbs(s string) bool {
	if !p.win {
		return strings.HasPrefix(s, "/")
	}
	s = p.slashes(s)
	return strings.HasPrefix(s, `\\`) || (len(s) >= 3 && isDriveLetter(s[0]) && s[1] == ':' && s[2] == '\\')
}

func (p pathRules) hasPrefix(s, prefix string) bool {
	if p.win {
		return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
	}
	return strings.HasPrefix(s, prefix)
}

func isDriveLetter(c byte) bool { return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' }

// winRootLen is the length of s's root: `\\server\share\`, `X:\`, `X:` or
// `\` (s already uses backslashes).
func winRootLen(s string) int {
	if strings.HasPrefix(s, `\\`) {
		rest := s[2:]
		i := strings.Index(rest, `\`)
		if i > 0 {
			j := strings.Index(rest[i+1:], `\`)
			if j > 0 {
				return 2 + i + 1 + j + 1
			}
			if len(rest) > i+1 {
				return len(s)
			}
		}
	}
	if len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':' {
		if len(s) >= 3 && s[2] == '\\' {
			return 3
		}
		return 2
	}
	if strings.HasPrefix(s, `\`) {
		return 1
	}
	return 0
}

// winNormalize is Node's path.win32.normalize for the paths Cursor builds:
// forward slashes become backslashes, repeated separators collapse, "."
// and ".." resolve, and a trailing separator stays.
func winNormalize(s string) string {
	if s == "" {
		return "."
	}
	s = strings.ReplaceAll(s, "/", `\`)
	var device string
	abs := false
	rest := s
	switch {
	case strings.HasPrefix(s, `\\`) && len(s) > 2 && s[2] != '\\':
		parts := strings.SplitN(strings.TrimLeft(s, `\`), `\`, 3)
		if len(parts) >= 2 && parts[0] != "" && parts[1] != "" {
			device = `\\` + parts[0] + `\` + parts[1]
			abs = true
			rest = ""
			if len(parts) == 3 {
				rest = parts[2]
			}
		} else {
			abs, rest = true, s
		}
	case len(s) >= 2 && isDriveLetter(s[0]) && s[1] == ':':
		device = s[:2]
		rest = s[2:]
		abs = strings.HasPrefix(rest, `\`)
	default:
		abs = strings.HasPrefix(s, `\`)
	}
	var out []string
	for _, seg := range strings.Split(rest, `\`) {
		switch seg {
		case "", ".":
		case "..":
			if len(out) > 0 && out[len(out)-1] != ".." {
				out = out[:len(out)-1]
			} else if !abs {
				out = append(out, "..")
			}
		default:
			out = append(out, seg)
		}
	}
	tail := strings.Join(out, `\`)
	if tail != "" && strings.HasSuffix(s, `\`) {
		tail += `\`
	}
	if tail == "" && !abs {
		tail = "."
	}
	if abs {
		return device + `\` + tail
	}
	return device + tail
}
