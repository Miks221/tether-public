package plugin

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

const (
	// EventChanged is emitted on install, removal, enable, disable and whenever
	// a plugin's status changes. It carries no manifest body.
	EventChanged = "plugin.changed"
	// EventJob is emitted when a background action finishes. It names the job
	// and does not include the result.
	EventJob = "plugin.job"
	// EventFromPlugin is a plugin's own event.emit, wrapped with the plugin id.
	EventFromPlugin = "plugin.event"

	syncDefault      = 45 * time.Second
	idleDefault      = 5 * time.Minute
	handshakeTimeout = 10 * time.Second
	concLimit        = 4
	crashLimit       = 5
	crashWindow      = 10 * time.Minute
	maxBackoff       = 60 * time.Second
	resultMax        = 64 << 10
	eventMax         = 4 << 10

	statusStopped  = "stopped"
	statusRunning  = "running"
	statusDisabled = "disabled"
	statusTampered = "tampered"
	statusBroken   = "broken"
	statusCrashed  = "crashed"
)

// Caller is who invoked a plugin action. Granted is consulted only for a
// remote caller; a local caller may run every action, including spend.
type Caller struct {
	Remote  bool
	Device  string
	Granted func(action string) bool
}

// CursorInfo is the read-only snapshot cursor.info returns. It never carries
// a token.
type CursorInfo struct {
	InstallDir string         `json:"install_dir"`
	Version    string         `json:"version"`
	Running    bool           `json:"running"`
	StateDB    string         `json:"state_db"`
	Account    *CursorAccount `json:"account,omitempty"`
}

// CursorAccount is the desktop sign-in cursor.info may report.
type CursorAccount struct {
	Sub   string `json:"sub"`
	Email string `json:"email"`
}

// SessionRequest is cursor.session.apply. The tokens are handed to the
// existing desktop and CLI switch and must not be logged.
type SessionRequest struct {
	AccessToken  string   `json:"access_token"`
	RefreshToken string   `json:"refresh_token"`
	Email        string   `json:"email,omitempty"`
	Targets      []string `json:"targets,omitempty"`
}

// TargetResult is one store's outcome. Reason is scrubbed of tokens.
type TargetResult struct {
	Target string `json:"target"`
	Action string `json:"action"`
	Method string `json:"method,omitempty"`
	Reason string `json:"reason,omitempty"`
}

// InfoFunc and ApplyFunc are the host services. Tests replace them so a
// plugin call never touches a real Cursor install or a real state.vscdb.
type (
	InfoFunc  func(context.Context) (CursorInfo, error)
	ApplyFunc func(context.Context, SessionRequest) ([]TargetResult, error)
	// AddFunc seals one structured sign-in into the pool. It does not switch
	// and it does not return a token.
	AddFunc func(context.Context, string, json.RawMessage) (id, email string, err error)
)

// Options configures a Manager. Zero durations use the design defaults
// (45s synchronous window, 5 minute idle, 1s restart backoff).
type Options struct {
	Node        config.Node
	HostVersion string
	Log         *slog.Logger
	Now         func() time.Time
	SyncAfter   time.Duration
	IdleAfter   time.Duration
	BackoffMin  time.Duration
	Info        InfoFunc
	Apply       ApplyFunc
	Add         AddFunc
	OnEvent     func(kind string, data any)
	OnActions   func(added, removed []string)
	// OnReady runs after the index is loaded and before plugin processes
	// start, so the node can publish the manager to its patch hook.
	OnReady func(*Manager)
	// Rebuild replays the Cursor patch from originals without rotating the
	// bridge key. Nil in tests that never install a patch.
	Rebuild func(ctx context.Context) error
	// PatchView reads which units the backup currently has applied.
	PatchView     func() PatchView
	FeatureStates func() map[string]string
	// PatchBridge is node.toml cursor.patch_bridge. Unit set is refused when
	// it is false; the owner can still run cursor patch apply.
	PatchBridge bool
}

func (o Options) event(kind string, data any) {
	if o.OnEvent != nil {
		o.OnEvent(kind, data)
	}
}

func (o Options) syncAfter() time.Duration {
	if o.SyncAfter > 0 {
		return o.SyncAfter
	}
	return syncDefault
}

func (o Options) idleAfter() time.Duration {
	if o.IdleAfter > 0 {
		return o.IdleAfter
	}
	return idleDefault
}

func (o Options) backoff() time.Duration {
	if o.BackoffMin > 0 {
		return o.BackoffMin
	}
	return time.Second
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Summary is one plugin as plugin.list and plugin.status return it.
type Summary struct {
	ID           string           `json:"id"`
	Name         string           `json:"name"`
	Version      string           `json:"version"`
	Mode         string           `json:"mode"`
	Enabled      bool             `json:"enabled"`
	Status       string           `json:"status"`
	Reason       string           `json:"reason,omitempty"`
	Hash         string           `json:"hash,omitempty"`
	InstalledAt  time.Time        `json:"installed_at,omitempty"`
	Permissions  []string         `json:"permissions"`
	Capabilities []CapabilityInfo `json:"capabilities,omitempty"`
	Actions      []ActionInfo     `json:"actions"`
	Units        []UnitInfo       `json:"units,omitempty"`
}

// UnitInfo is one patch unit on plugin.status and cursor.patch.status.
type UnitInfo struct {
	Unit    string `json:"unit"`
	Enabled bool   `json:"enabled"`
	Applied bool   `json:"applied"`
	Needs   string `json:"needs"`
	Reason  string `json:"reason,omitempty"`
}

// PatchView is the installer's view of the bridge and the applied units.
// Applied entries are "plugin/unit".
type PatchView struct {
	CursorVersion string
	BridgeApplied bool
	Status        string
	Applied       []string
}

// PatchSetResult is the cursor.patch.set result.
type PatchSetResult struct {
	Unit    string `json:"unit"`
	Enabled bool   `json:"enabled"`
	Applied bool   `json:"applied"`
	Needs   string `json:"needs"`
	Reason  string `json:"reason,omitempty"`
}

// PatchStatus is the cursor.patch.status result for one plugin.
type PatchStatus struct {
	CursorVersion string     `json:"cursor_version"`
	Applied       bool       `json:"applied"`
	Units         []UnitInfo `json:"units"`
}

// ActionInfo is one action on that list. Granted is true for a local caller.
// Spend actions are omitted for a remote caller.
type ActionInfo struct {
	Name    string      `json:"name"`
	Title   string      `json:"title"`
	Risk    string      `json:"risk"`
	Timeout string      `json:"timeout,omitempty"`
	Granted bool        `json:"granted"`
	Params  []ParamInfo `json:"params,omitempty"`
}

// ParamInfo describes one argument so a client can build a form.
type ParamInfo struct {
	Name     string   `json:"name"`
	Type     string   `json:"type"`
	Required bool     `json:"required,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Values   []string `json:"values,omitempty"`
}

// ListResult is the plugin.list result.
type ListResult struct {
	Plugins []Summary `json:"plugins"`
}
