package node

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/molten"
)

// moltenCacheFor is how long the installed version and a listing of
// candidate daemon roots are reused. The session directory under a listed
// root is looked up every time.
const moltenCacheFor = 30 * time.Second

// moltenHomeDir is the home directory the exit guard scans unless a test
// pins one.
var moltenHomeDir = func() (string, error) { return molten.HomeDir(runtime.GOOS, os.Getenv) }

// moltenExitState is the exit guard's per-node memory (n.mx).
type moltenExitState struct {
	mu      sync.Mutex
	home    string
	homeSet bool
	over    string
	overSet bool
	surf    molten.Surface
	surfSet bool
	pinned  bool               // setMoltenSurface: recognition leaves surf alone
	rec     molten.Recognition // the last recognition surf came from
	ver     moltenVersionCache
	cache   moltenRootCache
	ctl     moltenCtl   // the session library and the daemon (cursormolten.go)
	cards   moltenTable // interaction cards; its own lock, not ctl.mu
	kin     moltenKin   // subagent links and the follow-up gate (cursormolten_followups.go); their own locks
}

type moltenVersionCache struct {
	at      time.Time
	version string
}

// moltenRoot is one candidate daemon root and the name of its sessions
// directory under the spec that listed it.
type moltenRoot struct {
	dir      string
	sessions string
}

type moltenRootCache struct {
	key   string
	at    time.Time
	roots []moltenRoot
	trunc bool
}

func moltenFresh(at, now time.Time) bool {
	return !at.IsZero() && !now.Before(at) && now.Sub(at) < moltenCacheFor
}

// setMoltenHome pins the home directory the exit guard scans (tests).
func (n *Node) setMoltenHome(home string) {
	e := n.mx
	e.mu.Lock()
	e.home = home
	e.homeSet = true
	e.cache = moltenRootCache{}
	e.mu.Unlock()
}

// setMoltenOverride pins the configured daemon root the guard also scans
// (tests). Production reads [cursor] molten_daemon_dir.
func (n *Node) setMoltenOverride(dir string) {
	e := n.mx
	e.mu.Lock()
	e.over = dir
	e.overSet = true
	e.cache = moltenRootCache{}
	e.mu.Unlock()
}

// setMoltenSurface pins the surface (tests): recognition no longer changes
// it. Production sets it through recognizeMolten. Unset, a version that has
// a Molten spec stays unknown.
func (n *Node) setMoltenSurface(s molten.Surface) {
	e := n.mx
	e.mu.Lock()
	e.surf = s
	e.surfSet = true
	e.pinned = true
	e.mu.Unlock()
}

func (n *Node) moltenHome() string {
	e := n.mx
	e.mu.Lock()
	set, home := e.homeSet, e.home
	e.mu.Unlock()
	if set {
		return home
	}
	h, err := moltenHomeDir()
	if err != nil {
		return ""
	}
	return h
}

// cursorVersionNow is the configured Cursor version, else the installed
// one; "" when neither can be read.
func (n *Node) cursorVersionNow() string {
	if v := strings.TrimSpace(n.cfg.Cursor.Version); v != "" {
		return v
	}
	now := n.now()
	e := n.mx
	e.mu.Lock()
	c := e.ver
	e.mu.Unlock()
	if moltenFresh(c.at, now) {
		return c.version
	}
	var v string
	if c := n.cursorCtl(); c != nil {
		v = strings.TrimSpace(c.Version())
	}
	e.mu.Lock()
	e.ver = moltenVersionCache{at: now, version: v}
	e.mu.Unlock()
	return v
}

// moltenSpecs is the Molten spec of the Cursor version in use, none when
// that version has no spec. A version that cannot be read is not taken for
// one without Molten: it is every registered spec, and version is "".
func (n *Node) moltenSpecs() (specs []*molten.Spec, version string) {
	version = n.cursorVersionNow()
	if version == "" {
		return adapters.MoltenSpecs(), ""
	}
	if s := adapters.MoltenFor(version); s != nil {
		return []*molten.Spec{s}, version
	}
	return nil, version
}

// moltenSurface is glass when this Cursor has no Molten spec, and when the
// switch is off (recognition does not run). Otherwise it is whatever was
// set, or unknown before the first recognition.
func (n *Node) moltenSurface() molten.Surface {
	if specs, _ := n.moltenSpecs(); len(specs) == 0 || !n.cfg.Cursor.MoltenEnabled() {
		return molten.SurfaceGlass
	}
	e := n.mx
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.surfSet {
		return molten.SurfaceUnknown
	}
	return e.surf
}

// moltenDeeplinkOK: a version with a Molten spec may open a prompt deeplink
// only while the surface is the built-in agent window. With the version
// unread, that holds only where a Molten session exists.
func (n *Node) moltenDeeplinkOK() bool {
	specs, version := n.moltenSpecs()
	if len(specs) == 0 || version == "" && !n.moltenPresent() {
		return true
	}
	return n.moltenSurface() == molten.SurfaceGlass
}

func (n *Node) moltenOverride() string {
	e := n.mx
	e.mu.Lock()
	set, dir := e.overSet, e.over
	e.mu.Unlock()
	if set {
		return dir
	}
	return n.cfg.Cursor.MoltenDaemonDir
}

func (n *Node) moltenDataFolder(spec *molten.Spec) string {
	app := launch.AppDir(launch.Resolve(n.cfg.Cursor.Executable))
	if name, err := molten.ProductDataFolder(app); err == nil && name != "" {
		return name
	}
	return spec.Root.DefaultDataFolder
}

// moltenRoots lists the candidate daemon roots of every spec in specs.
func (n *Node) moltenRoots(specs []*molten.Spec, version string) (roots []moltenRoot, trunc bool) {
	home := n.moltenHome()
	override := n.moltenOverride()
	folders := make([]string, len(specs))
	parts := []string{runtime.GOOS, home, override, version}
	for i, s := range specs {
		folders[i] = n.moltenDataFolder(s)
		parts = append(parts, folders[i])
	}
	key := strings.Join(parts, "\x00")
	now := n.now()
	e := n.mx
	e.mu.Lock()
	c := e.cache
	if c.key == key && moltenFresh(c.at, now) {
		roots = append([]moltenRoot(nil), c.roots...)
		trunc = c.trunc
		e.mu.Unlock()
		return roots, trunc
	}
	e.mu.Unlock()

	seen := map[moltenRoot]bool{}
	var list []moltenRoot
	for i, s := range specs {
		var extra []string
		if home != "" {
			extra = append(extra, molten.DefaultRoot(runtime.GOOS, home, s.Root, folders[i]))
		}
		if override != "" {
			extra = append(extra, override)
		}
		dirs, cut := molten.CandidateRoots(home, s.Root, extra...)
		trunc = trunc || cut
		for _, d := range dirs {
			r := moltenRoot{dir: d, sessions: s.Root.Sessions}
			if !seen[r] {
				seen[r] = true
				list = append(list, r)
			}
		}
	}
	e.mu.Lock()
	e.cache = moltenRootCache{key: key, at: now, roots: list, trunc: trunc}
	e.mu.Unlock()
	return append([]moltenRoot(nil), list...), trunc
}

// ownCause is why a conversation counts as a Molten session, or does not.
type ownCause int

const (
	ownNone   ownCause = iota // not a Molten session
	ownDir                    // its session directory is there
	ownUnsure                 // a check failed, so it cannot be ruled out
	ownTrunc                  // the candidate list was cut off
)

// owned reports whether conv is a Molten session: its directory exists under
// any candidate daemon root, a check could not tell, or the candidate list
// was cut off. The check runs with the switch off. A listing that was cut
// off cannot rule a conversation out. Writes use this. A read uses ownReason
// and does not treat a cut-off list as a Molten page.
func (n *Node) owned(conv string) bool {
	hit, _ := n.ownReason(conv)
	return hit
}

// ownReason is owned together with why. ownTrunc still counts as owned.
func (n *Node) ownReason(conv string) (bool, ownCause) {
	if !validConv(conv) {
		return false, ownNone
	}
	specs, version := n.moltenSpecs()
	if len(specs) == 0 {
		return false, ownNone
	}
	roots, trunc := n.moltenRoots(specs, version)
	for _, r := range roots {
		if fi, err := os.Lstat(r.dir); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return true, ownUnsure
		} else if fi.Mode()&os.ModeSymlink != 0 {
			// A dangling link is not a root. Any other Stat failure means the
			// target is there but this user cannot tell, so the id counts.
			if fi, err = os.Stat(r.dir); err != nil {
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return true, ownUnsure
			} else if !fi.IsDir() {
				continue
			}
		} else if !fi.IsDir() {
			continue
		}
		p := filepath.Join(r.dir, r.sessions, conv)
		if filepath.Base(p) != conv {
			continue
		}
		fi, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return true, ownUnsure
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsDir() {
			continue
		}
		return true, ownDir
	}
	if trunc {
		return true, ownTrunc
	}
	return false, ownNone
}

// moltenPresent: this Cursor may run Molten and some candidate root holds
// at least one session (or the listing was cut off). A write whose
// conversation cannot be told is refused only then.
func (n *Node) moltenPresent() bool {
	specs, version := n.moltenSpecs()
	if len(specs) == 0 {
		return false
	}
	roots, trunc := n.moltenRoots(specs, version)
	if trunc {
		return true
	}
	for _, r := range roots {
		if hasSubdir(filepath.Join(r.dir, r.sessions)) {
			return true
		}
	}
	return false
}

func hasSubdir(dir string) bool {
	f, err := os.Open(dir)
	if err != nil {
		return false
	}
	defer f.Close()
	for {
		ents, err := f.ReadDir(64)
		for _, e := range ents {
			if e.IsDir() {
				return true
			}
		}
		if err != nil {
			return false
		}
	}
}

// moltenRefuses: a write aimed at conv must not leave through the
// workbench. "" is a target that could not be told.
func (n *Node) moltenRefuses(conv string) bool {
	if conv == "" {
		return n.moltenPresent()
	}
	return n.owned(conv)
}

// bridgeOpKind says what a bridge op does to Cursor. An op missing here is
// a write to the conversation in front: a new op is refused for a Molten
// conversation until it is listed.
type bridgeOpKind int

const (
	opConversation bridgeOpKind = iota // writes to a conversation: the one named, else the one in front
	opRead                             // reads, or asks how a send would go
	opWindow                           // acts on the window or a new agent, not on an existing conversation
)

var bridgeOps = map[string]bridgeOpKind{
	"answer_question":   opConversation,
	"click":             opConversation,
	"mark_read":         opConversation,
	"open_conversation": opConversation,
	"queue_remove":      opConversation,
	"resume":            opConversation,
	"send":              opConversation,
	"set_model":         opConversation,
	"submit":            opConversation,

	"follow":      opRead,
	"inspect":     opRead,
	"login_state": opRead,
	"models":      opRead,

	"login_link":      opWindow,
	"new_agent":       opWindow,
	"new_chat":        opWindow,
	"reload":          opWindow,
	"subagent_models": opWindow,
}

// bridgeArgConv is the conversation an op names, when it names one.
func bridgeArgConv(args any) string {
	switch a := args.(type) {
	case map[string]string:
		if a["conversation"] != "" {
			return a["conversation"]
		}
		return a["id"]
	case map[string]any:
		if s, _ := a["conversation"].(string); s != "" {
			return s
		}
		if s, _ := a["id"].(string); s != "" {
			return s
		}
	}
	return ""
}

// bridgeOpTarget is the conversation an op that names none acts on in
// window c: a card's own conversation, else the one in front.
func bridgeOpTarget(c *bridgeConn, op string, args any) string {
	st := c.snapshot()
	if op == "click" {
		var id string
		switch a := args.(type) {
		case map[string]any:
			id, _ = a["card_id"].(string)
		case map[string]string:
			id = a["card_id"]
		}
		for _, k := range st.Cards {
			if k.ID == id {
				return cardConversation(k, st.Active)
			}
		}
	}
	return st.Active
}

// bridgeExitRefused is the last check before an op reaches window c: a
// write whose conversation is a Molten one does not go, nor one whose
// conversation cannot be told where Molten sessions exist. A submit is let
// through only on the glassSubmitOK exception.
func (n *Node) bridgeExitRefused(c *bridgeConn, op string, args any) bool {
	if op == "new_chat" && !c.snapshot().Glass {
		// A classic window types the prompt into whichever conversation
		// comes to the front after New Agent, which may be a Molten one.
		return n.moltenPresent()
	}
	conv := bridgeArgConv(args)
	if conv == "" {
		if kind, known := bridgeOps[op]; known && kind != opConversation {
			return false
		}
		conv = bridgeOpTarget(c, op, args)
	}
	if !n.moltenRefuses(conv) {
		return false
	}
	return conv == "" || op != "submit" || !n.glassSubmitOK(conv)
}

// glassSubmitOK is the one workbench exception: the switch is on, the
// surface is the built-in window, and the old library also has conv.
// The switch forces that surface on its own, so it is not enough by itself.
func (n *Node) glassSubmitOK(conv string) bool {
	if !n.cfg.Cursor.MoltenEnabled() {
		return false
	}
	if n.moltenSurface() != molten.SurfaceGlass {
		return false
	}
	return n.legacyHas(conv)
}

func (n *Node) legacyHas(conv string) bool {
	h, err := n.history()
	if err != nil || h == nil {
		return false
	}
	list, err := h.List(context.Background(), db.ListOptions{Limit: db.MaxLimit})
	if err != nil {
		return false
	}
	for _, row := range list {
		if row.ID == conv {
			return true
		}
	}
	return false
}
