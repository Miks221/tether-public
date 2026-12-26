// Package adapters maps a Cursor version to its control-plane adapter: the
// patch installer and the bridge script that ships with it. Cursor's private
// structure (workbench files, selectors, UI texts) lives only in the version
// packages below this one.
package adapters

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

var (
	ErrVersion    = errors.New("cursor adapter: installed Cursor version is not the one this adapter supports")
	ErrNotPatched = errors.New("cursor adapter: no tether patch backup found")
	ErrInconsist  = errors.New("cursor adapter: install checksums do not verify")
)

// BridgeProtocol numbers the handshake between the node and the bridge
// scripts of this build. Every adapter renders it into its script, and the
// node refuses scripts that send another number (installed by another
// tether build).
const BridgeProtocol = 2

// MoltenLoginProtocol numbers the /molten-login handshake. A script that
// sends another number is closed before any begin or session.deliver.
const MoltenLoginProtocol = 1

// Files tether itself writes under resources/app. A patch unit must not name
// one: the bridge key and the workbench tag stay tether's.
const (
	ProductJSON   = "product.json"
	WorkbenchHTML = "out/vs/code/electron-sandbox/workbench/workbench.html"
	BridgeScript  = "out/vs/code/electron-sandbox/workbench/tether-bridge.js"
)

// FeaturePlugin is the plugin id of a built-in feature unit. Plugin install
// refuses this id; only the process-local feature transform may use it.
const FeaturePlugin = "tether"

// Feature statuses an installer reports. pending-restart is a node status:
// the installer itself says applied once the bytes are written.
const (
	FeatureApplied        = "applied"
	FeatureUnsupported    = "unsupported-build"
	FeatureFailed         = "failed"
	FeaturePendingRestart = "pending-restart"
	FeatureOff            = "off"
	// FeatureHeld is a ticked point while the extension switch is off.
	FeatureHeld = "held"
)

// TetherFile reports whether rel is one of the three paths above.
func TetherFile(rel string) bool {
	switch rel {
	case ProductJSON, WorkbenchHTML, BridgeScript:
		return true
	default:
		return false
	}
}

// ForeignMarkers are substrings that mean some other tool already rewrote a
// Cursor file. The installer refuses a first backup of a file that contains
// one. The list lives here so every caller shares it. Cursor's own bundles
// carry protobuf names that start with SAND_BOX_ (SAND_BOX_ACTION_KILL and the
// like), so that prefix alone is not a marker: the other tool's are its
// comment tags and its globals.
var ForeignMarkers = []string{
	"YUHE_ROUTE_TABLE_V1",
	"/*SAND_BOX_",
	"__SAND_BOX_",
	"SandClientModeStream",
}

// ApplyOptions parameterise the bridge script written by Apply.
type ApplyOptions struct {
	BridgeURL string // ws://127.0.0.1:<port>/bridge
	Key       []byte // 32-byte bridge key, rotated on every apply
	// TokenDeliver fills the bridge's molten-login gate. Off leaves the
	// constants false and empty, so the script does not dial and does not
	// carry the molten-login key.
	TokenDeliver   bool
	MoltenLoginURL string
	MoltenLoginKey []byte
}

// TransformFile is one file a patch unit rewrites. Path is relative to
// resources/app. In and Out are copies outside the install.
type TransformFile struct {
	Path string `json:"path"`
	In   string `json:"in"`
	Out  string `json:"out"`
}

// Unit is one patch unit in a rebuild. Rebuild sorts by plugin id, then unit id.
type Unit struct {
	Plugin string
	ID     string
	Files  []string
	Needs  string
}

// NewFile is a feature file whose original is absent. Revert deletes it.
// Mode 0 means 0600.
type NewFile struct {
	Rel  string
	Mode os.FileMode
}

// Feature is one optional built-in patch. Builds maps a Cursor version to
// each existing file's original SHA-256. A version or OS that is not listed
// is unsupported-build and does not change those files. Transform must be
// deterministic. Tests pass a fake Feature on RebuildOptions when they do
// not want the registered catalog.
type Feature struct {
	Name  string
	Files []string
	// FilesFor names the existing files for one Cursor version, for a point
	// whose file names change with each build. Nil means Files. An empty
	// answer is unsupported-build.
	FilesFor func(version string) []string
	// Requires are points that must be in the same rebuild. One that is not
	// leaves this point at needs-<name> with its files untouched.
	Requires []string
	NewFiles []NewFile
	Builds   map[string]map[string]string
	Anchor   func(rel string, original []byte) int
	// MissUnsupported: Anchor 0 is unsupported-build and the file is left
	// as it was. Any other count that is not 1 is still failed. Used when
	// a missing dual-token writer must not fall through to a weaker one.
	MissUnsupported bool
	Transform       func(rel string, original []byte) ([]byte, error)
	// Bind receives the loopback URL and the key this rebuild embeds.
	// Nil means the feature does not carry a key.
	Bind func(url string, key []byte)
}

// LoginPage names the browser login link a version registers. Host and Path
// are exact values. This type does not decide whether a link is allowed.
type LoginPage struct {
	Host string
	Path string
}

// FeatureState is one feature after a rebuild.
type FeatureState struct {
	Name   string `json:"name"`
	Status string `json:"status"`
}

// FilesOf is the existing files f changes on version, and whether f names
// any for it: FilesFor when set, Files otherwise.
func FilesOf(f Feature, version string) ([]string, bool) {
	if f.FilesFor == nil {
		return append([]string{}, f.Files...), true
	}
	files := f.FilesFor(version)
	return append([]string{}, files...), len(files) > 0
}

// FeatureNeeds is the status of a point whose required point is not in the
// rebuild.
func FeatureNeeds(name string) string { return "needs-" + name }

// Extension is the name of the switch over every optional point; it is not
// a point itself.
const Extension = "extension"

var publicFeatures = []string{"molten-login", "token-deliver", "molten-shortcode", "molten-model-chip"}

// PublicFeatureNames are the only names cursor.patch.feature and the local
// CLI accept, in display order. A test feature is not in this list.
func PublicFeatureNames() []string {
	return append([]string{}, publicFeatures...)
}

// PublicFeature reports whether name is exactly one of those names.
func PublicFeature(name string) bool {
	for _, n := range publicFeatures {
		if n == name {
			return true
		}
	}
	return false
}

// PublicFeatureError is the refusal for a name that is not one of them.
func PublicFeatureError() string {
	return "name must be one of " + strings.Join(publicFeatures, ", ")
}

// TransformFunc runs one unit. A non-nil error fails the whole rebuild
// before any install file is replaced.
type TransformFunc func(ctx context.Context, pluginID, unit string, files []TransformFile) error

// RebuildOptions is one rebuild of resources/app from the backup originals.
// Explicit is cursor patch apply (the caller rotated the bridge key into
// Key). A unit set or a plugin state change leaves Explicit false: a Cursor
// upgrade is reported and not rewritten, and Key is the key already on disk.
type RebuildOptions struct {
	BridgeURL string
	Key       []byte
	Explicit  bool
	Units     []Unit
	StateDir  string
	Transform TransformFunc
	// Features are built-in units (plugin id tether). FeatureOS empty means
	// the process GOOS. Windows does not register features and does not resign.
	Features  []Feature
	FeatureOS string
	// MoltenURL and MoltenKey are embedded in the bridge only when the
	// token-deliver unit is actually applied. Empty leaves that gate off.
	MoltenURL string
	MoltenKey []byte
}

// File is the state of one file the patch manages.
type File struct {
	Path  string `json:"path"`
	State string `json:"state"` // ok | patched | written | restored | removed | missing | mismatch
}

// Report describes an install after an operation.
type Report struct {
	Version  string         `json:"version"`
	Patched  bool           `json:"patched"`
	Files    []File         `json:"files"`
	Problems []string       `json:"problems,omitempty"`
	Warnings []string       `json:"warnings,omitempty"` // worth knowing; they do not fail verification
	Status   string         `json:"status,omitempty"`   // cursor-updated when the backup is from another Cursor version
	Units    []string       `json:"units,omitempty"`    // plugin/unit ids recorded in the backup
	Wrote    []string       `json:"wrote,omitempty"`    // files this rebuild replaced
	Features []FeatureState `json:"features,omitempty"` // built-in features this rebuild considered
}

// OK is true when verification found nothing wrong.
func (r Report) OK() bool { return len(r.Problems) == 0 }

// SignSlot is one codesign target relative to the .app root.
// Files means the directory holds Mach-O files that are each signed,
// not the directory itself. The relative paths are version-private and
// stay in the version package that returns them.
type SignSlot struct {
	Rel   string
	Files bool
}

// Installer patches one Cursor install (its resources/app directory).
type Installer interface {
	Apply(ApplyOptions) (Report, error)
	Rebuild(context.Context, RebuildOptions) (Report, error)
	Verify(key []byte) Report
	Revert() (Report, error)
	Backed() bool // a patch backup exists, so Revert has something to work with
}

// Adapter is one supported Cursor version.
type Adapter struct {
	Version string
	// LoginMapping supplies the version-specific desktop credential keys.
	LoginMapping func() db.Mapping
	// LoginShape supplies the version's token layout: prefixes, identity
	// keys, device-key rows and whether a running desktop accepts a
	// deeplink that carries tokens. Nil means the version has not said.
	LoginShape func() LoginShape
	// Features lists this version's built-in optional patches. Nil means the
	// catalog is empty (no molten-login or token-deliver bytes in this build).
	Features func() []Feature
	// LoginPage names this version's browser login URL. Nil means the version
	// has not named one. A link is allowed only when its path equals
	// LoginShape.LoginPath exactly.
	LoginPage func() LoginPage
	// SignOrder is this version's inside-out codesign order.
	// Nil means the version cannot be resigned.
	SignOrder    func() []SignSlot
	NewInstaller func(appDir, backupDir string) Installer
	Rules        func() []Rule   // card classification table, most specific first
	CardLabels   func() []string // every button label the bridge script scans for
	// TurnEnd reads the composer status a window reports: TurnRunning while
	// the turn runs, TurnStopped or TurnCompleted once it has ended, or ""
	// when the status says none of these.
	TurnEnd func(composerStatus string) string
	// ErrorKind names an error kind the script reports for a stopped
	// conversation, and says whether it is about the plan or the account
	// (usage, rate or spend limits), which only a person settles. "" for a
	// number the version does not know.
	ErrorKind func(kind int) (name string, quota bool)
}

// How a turn stands, as an adapter's TurnEnd reads it.
const (
	TurnRunning   = "running"   // it is still running
	TurnStopped   = "stopped"   // the user stopped it
	TurnCompleted = "completed" // it ran to its end
)

// Interrupt classes a card can fall into. Stopped is a turn that broke off
// on a card offering the editor's own resume that no other rule claims.
const (
	ClassNetwork    = "network"
	ClassStopped    = "stopped"
	ClassQuota      = "quota"
	ClassBilling    = "billing"
	ClassModelTerms = "model-terms"
	ClassApproval   = "approval"
	ClassUnknown    = "unknown"
)

// KnownClass reports whether c is one of the classes above.
func KnownClass(c string) bool {
	switch c {
	case ClassNetwork, ClassStopped, ClassQuota, ClassBilling, ClassModelTerms, ClassApproval, ClassUnknown:
		return true
	}
	return false
}

// Clickable reports whether the node may ever press a button on a card of
// class c. Billing, quota and unknown cards are only reported.
func Clickable(c string) bool {
	return c == ClassNetwork || c == ClassStopped || c == ClassModelTerms || c == ClassApproval
}

const maxLabel = 80

// Rule recognises one kind of card by its text and button labels and names
// the labels that mean "go ahead" and "no".
type Rule struct {
	Class   string
	Text    *regexp.Regexp // nil = any text
	Buttons []string       // the card must show at least one of these (empty = any)
	Accept  []string       // resume / accept / allow, in preference order
	Reject  []string       // deny / skip, in preference order
	Both    bool           // require one Accept and one Reject label on the card
}

// Matches reports whether a card with this text and these buttons fits.
func (r Rule) Matches(text string, buttons []string) bool {
	if r.Text != nil && !r.Text.MatchString(text) {
		return false
	}
	if len(r.Buttons) > 0 && first(r.Buttons, buttons) == "" {
		return false
	}
	if r.Both && (first(r.Accept, buttons) == "" || first(r.Reject, buttons) == "") {
		return false
	}
	return true
}

// AcceptLabel / RejectLabel pick the first preferred label the card shows.
func (r Rule) AcceptLabel(buttons []string) string { return first(r.Accept, buttons) }
func (r Rule) RejectLabel(buttons []string) string { return first(r.Reject, buttons) }

// Check reports why a rule cannot be used. Built-in tables and the rules
// node.toml adds go through the same check.
func (r Rule) Check() error {
	if !KnownClass(r.Class) {
		return fmt.Errorf("unknown class %q", r.Class)
	}
	if r.Both && (len(r.Accept) == 0 || len(r.Reject) == 0) {
		return errors.New("both = true needs accept and reject labels")
	}
	if r.Text == nil && len(r.Buttons) == 0 && !r.Both {
		return errors.New("needs text, buttons or both = true; otherwise it claims every card")
	}
	if (len(r.Accept) > 0 || len(r.Reject) > 0) && !Clickable(r.Class) {
		return fmt.Errorf("%s cards are only reported; accept / reject labels are not allowed", r.Class)
	}
	for _, group := range [][]string{r.Buttons, r.Accept, r.Reject} {
		for _, l := range group {
			if !ValidLabel(l) {
				return fmt.Errorf("label %q must be 1-%d visible characters without surrounding spaces", l, maxLabel)
			}
		}
	}
	return nil
}

// ValidLabel reports whether l can be a button label: the bridge compares
// the trimmed button text exactly, so a label carries no outer spaces.
func ValidLabel(l string) bool {
	if l == "" || l != strings.TrimSpace(l) || utf8.RuneCountInString(l) > maxLabel || !utf8.ValidString(l) {
		return false
	}
	for _, c := range l {
		if unicode.IsControl(c) {
			return false
		}
	}
	return true
}

// Classify returns the first rule that matches.
func Classify(rules []Rule, text string, buttons []string) (Rule, bool) {
	for _, r := range rules {
		if r.Matches(text, buttons) {
			return r, true
		}
	}
	return Rule{Class: ClassUnknown}, false
}

// NoClick is the set of labels the node never presses: every label a
// billing or quota rule names, in the built-in tables and in the rules
// node.toml adds. A label a built-in table also names as the accept or
// reject label of a clickable class stays pressable ("Try again" shows on
// quota and network cards alike); rules from node.toml cannot lift one.
func NoClick(builtin, custom []Rule) map[string]bool {
	set := map[string]bool{}
	for _, rules := range [][]Rule{builtin, custom} {
		for _, r := range rules {
			if r.Class != ClassBilling && r.Class != ClassQuota {
				continue
			}
			for _, group := range [][]string{r.Buttons, r.Accept, r.Reject} {
				for _, l := range group {
					set[l] = true
				}
			}
		}
	}
	for _, r := range builtin {
		if Clickable(r.Class) {
			for _, group := range [][]string{r.Accept, r.Reject} {
				for _, l := range group {
					delete(set, l)
				}
			}
		}
	}
	return set
}

// Labels lists every button label the rules refer to, sorted and unique.
func Labels(rules []Rule, extra ...string) []string {
	set := map[string]bool{}
	for _, r := range rules {
		for _, group := range [][]string{r.Buttons, r.Accept, r.Reject} {
			for _, l := range group {
				set[l] = true
			}
		}
	}
	for _, l := range extra {
		set[l] = true
	}
	out := make([]string, 0, len(set))
	for l := range set {
		out = append(out, l)
	}
	sort.Strings(out)
	return out
}

func first(wanted, present []string) string {
	for _, w := range wanted {
		for _, p := range present {
			if p == w {
				return w
			}
		}
	}
	return ""
}

var (
	mu       sync.RWMutex
	registry = map[string]Adapter{}
)

// Register is called from a version package's init.
func Register(a Adapter) {
	mu.Lock()
	defer mu.Unlock()
	registry[a.Version] = a
}

// For returns the adapter for a Cursor version.
func For(version string) (Adapter, bool) {
	mu.RLock()
	defer mu.RUnlock()
	a, ok := registry[version]
	return a, ok
}

// BuiltinRules returns the card tables of every registered version.
func BuiltinRules() []Rule {
	var out []Rule
	for _, v := range Versions() {
		if a, ok := For(v); ok && a.Rules != nil {
			out = append(out, a.Rules()...)
		}
	}
	return out
}

// Versions lists the supported Cursor versions.
func Versions() []string {
	mu.RLock()
	defer mu.RUnlock()
	out := make([]string, 0, len(registry))
	for v := range registry {
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}
