// Package codex drives the Codex desktop app: its conversation history read
// only (state_5.sqlite and the rollout files), sends through the app's own
// IPC router as a thread follower, and managed turns through a codex
// app-server of tether's own.
//
// Codex's install, configuration and data are never written; auth.json and
// key files are never read.
package codex

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Paths locates one user's Codex.
type Paths struct {
	Home       string // $CODEX_HOME, else ~/.codex
	Executable string // codex CLI for managed turns; "" = not found
}

// Discover resolves the Codex home and CLI. home and executable override the
// defaults when set (node.toml [codex]).
func Discover(home, executable string) Paths {
	if home == "" {
		home = os.Getenv("CODEX_HOME")
	}
	if home == "" {
		if h, err := os.UserHomeDir(); err == nil {
			home = filepath.Join(h, ".codex")
		}
	}
	if executable == "" {
		executable = findExecutable()
	}
	return Paths{Home: home, Executable: executable}
}

// StateDB is the thread index Codex keeps next to its sessions.
func (p Paths) StateDB() string { return filepath.Join(p.Home, "state_5.sqlite") }

// Installed reports whether Codex has run for this user.
func (p Paths) Installed() bool {
	if p.Home == "" {
		return false
	}
	st, err := os.Stat(p.StateDB())
	return err == nil && st.Mode().IsRegular()
}

// IPCAddrs are the router endpoints to try, newest location first.
func (p Paths) IPCAddrs() []string {
	if runtime.GOOS == "windows" {
		return []string{`\\.\pipe\codex-ipc`}
	}
	addrs := []string{filepath.Join(p.Home, "ipc", "ipc.sock")}
	name := "ipc.sock"
	if uid := os.Getuid(); uid > 0 {
		name = "ipc-" + strconv.Itoa(uid) + ".sock"
	}
	return append(addrs, filepath.Join(os.TempDir(), "codex-ipc", name))
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ValidID reports whether id is a Codex thread id (a lower-case uuid).
func ValidID(id string) bool { return uuidPattern.MatchString(id) }

// ErrBadID is returned for anything that is not a thread id.
var ErrBadID = errors.New("codex: invalid conversation id")

func findExecutable() string {
	if runtime.GOOS == "darwin" {
		if path := macCLI(); path != "" {
			return path
		}
	}
	for _, c := range executableCandidates() {
		if st, err := os.Stat(c); err == nil && st.Mode().IsRegular() {
			return c
		}
	}
	return ""
}

// 0.179 enforces a single writer across app-servers. Do not try to
// resume from disk with an older or unidentifiable CLI.
func (p Paths) SupportsResume() bool {
	return writerAware(p.version())
}

func (p Paths) version() string {
	if p.Executable == "" {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.Executable, "--version")
	cmd.Dir = os.TempDir()
	if p.Home != "" {
		home, err := filepath.Abs(p.Home)
		if err != nil {
			return ""
		}
		cmd.Env = append(cmd.Environ(), "CODEX_HOME="+home)
	}
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

var cliVersion = regexp.MustCompile(`^codex-cli ([0-9]+)\.([0-9]+)\.([0-9]+)(?:[-+][a-zA-Z0-9.-]+)?$`)

func versionParts(v string) []int {
	match := cliVersion.FindStringSubmatch(v)
	if match == nil {
		return nil
	}
	parts := make([]int, 3)
	for i, s := range match[1:] {
		n, err := strconv.Atoi(s)
		if err != nil {
			return nil
		}
		parts[i] = n
	}
	return parts
}

func writerAware(v string) bool {
	return slices.Compare(versionParts(v), []int{0, 179, 0}) >= 0
}

// Side-by-side desktop bundles may be newer than ChatGPT.app. Only
// consider numeric versions in /Applications and run the signed CLI
// itself, never a wrapper from a newly discovered bundle.
var macCLI = sync.OnceValue(func() string {
	return macBundleCLI("/Applications", func(path string) string {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		const req = `anchor apple generic and identifier "codex" and certificate leaf[subject.OU] = "2DC432GLL2"`
		if exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", "-R="+req, path).Run() != nil {
			return ""
		}
		return (Paths{Executable: path}).version()
	})
})

func macBundleCLI(dir string, verifiedVersion func(string) string) string {
	names := regexp.MustCompile(`^(ChatGPT|Codex)( [0-9]+(\.[0-9]+){1,3})?\.app$`)
	entries, _ := os.ReadDir(dir)
	var best string
	var newest []int
	for _, e := range entries {
		if !e.IsDir() || !names.MatchString(e.Name()) {
			continue
		}
		path := filepath.Join(dir, e.Name(), "Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS/codex")
		st, err := os.Lstat(path)
		if err != nil || !st.Mode().IsRegular() {
			continue
		}
		if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
			continue
		}
		if v := versionParts(verifiedVersion(path)); slices.Compare(v, newest) > 0 {
			best, newest = path, v
		}
	}
	return best
}

// executableCandidates lists the CLIs Codex desktop ships, newest first.
func executableCandidates() []string {
	switch runtime.GOOS {
	case "windows":
		local := os.Getenv("LOCALAPPDATA")
		if local == "" {
			return nil
		}
		entries, err := os.ReadDir(filepath.Join(local, "OpenAI", "Codex", "bin"))
		if err != nil {
			return nil
		}
		dir := filepath.Join(local, "OpenAI", "Codex", "bin")
		type cand struct {
			path string
			mod  int64
		}
		var cs []cand
		for _, e := range entries {
			p := filepath.Join(dir, e.Name(), "codex.exe")
			if st, err := os.Stat(p); err == nil && e.IsDir() {
				cs = append(cs, cand{p, st.ModTime().UnixNano()})
			}
		}
		sort.Slice(cs, func(i, j int) bool { return cs[i].mod > cs[j].mod })
		out := make([]string, len(cs))
		for i, c := range cs {
			out[i] = c.path
		}
		return out
	case "darwin":
		return []string{
			"/Applications/ChatGPT.app/Contents/Resources/codex-cli/bin/codex",
			"/Applications/Codex.app/Contents/Resources/codex-cli/bin/codex",
			"/Applications/Codex.app/Contents/Resources/codex",
		}
	}
	return nil
}
