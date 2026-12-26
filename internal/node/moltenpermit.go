package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/protocol"
)

// moltenExecMode is the Agents window's permission push for workspace.
// A missing mode file is ask-every-time with no sandbox, which is what the
// window pushes before an admin answer and for its default mode. A sandbox
// mode stays inside the workspace. The workspace permissions file may lower
// the mode to ask. It may raise a new chat to unrestricted for the owner's
// own computer, and for a remote caller only when the global mode is already
// full_yolo or the workspace is listed in workspace-trust.json. An untrusted
// workspace is refused when trust is on, and nothing is pushed.
func (n *Node) moltenExecMode(caller Caller, workspace string) (rpc.ExecMode, error) {
	return moltenExecFrom(caller.Remote, workspace, n.moltenRunModesPath(), n.executionMode(hostCursor))
}

func (n *Node) moltenRunModesPath() string {
	if n.moltenModesPinned {
		return n.moltenModesFile
	}
	if dir := os.Getenv("MOLTEN_GLASS_USER_DATA"); dir != "" {
		return filepath.Join(dir, "run-modes.json")
	}
	// A service does not inherit the window's environment. Resolve the same
	// profile as Cursor history without opening the database.
	legacy := ""
	if n.cfg.Cursor.StateDB == "" {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			legacy = filepath.Join(home, ".molten-glass")
		}
	}
	return moltenProfileModesPath(n.statePath(), legacy)
}

func moltenProfileModesPath(stateDB, legacy string) string {
	storage := filepath.Dir(stateDB)
	layout := filepath.Base(filepath.Dir(storage)) + "/" + filepath.Base(storage)
	valid := layout == "User/globalStorage"
	if runtime.GOOS == "windows" {
		valid = strings.EqualFold(layout, "User/globalStorage")
	}
	if !filepath.IsAbs(stateDB) || !valid {
		return ""
	}
	dir := molten.EngineDir(runtime.GOOS, stateDB)
	// Only a missing default engine directory selects standalone Molten.
	// Never mix a profile's trust list with another profile's permissions.
	if legacy != "" {
		if _, err := os.Lstat(dir); os.IsNotExist(err) {
			dir = legacy
		}
	}
	return filepath.Join(dir, "run-modes.json")
}

func moltenExecFrom(remote bool, workspace, modesPath, preference string) (rpc.ExecMode, error) {
	mode := "ask_every_time"
	trustOn := false
	if modesPath != "" {
		mode, trustOn = readRunModes(modesPath)
	}
	trustDir := ""
	if modesPath != "" {
		trustDir = filepath.Dir(modesPath)
	}
	trusted := workspaceTrusted(trustDir, workspace)
	if trustOn && !trusted {
		return 0, protocol.NewError(protocol.CodeBadRequest, "new chat: this workspace is not trusted in Cursor; nothing was sent")
	}
	approval := readApproval(filepath.Join(workspace, ".cursor", "permissions.json"))
	if approval == "manual" || preference == "ask" {
		return rpc.ExecAsk, nil
	}
	if preference == "sandbox" {
		return rpc.ExecSandbox, nil
	}
	if (preference == "full" || approval == "unrestricted") && (!remote || mode == "full_yolo" || trusted) {
		return rpc.ExecUnrestricted, nil
	}
	switch mode {
	case "yolo_with_sandbox", "smart_auto_with_sandbox":
		return rpc.ExecSandbox, nil
	case "full_yolo":
		return rpc.ExecUnrestricted, nil
	default:
		return rpc.ExecAsk, nil
	}
}

func readRunModes(path string) (mode string, trust bool) {
	mode = "ask_every_time"
	raw, err := readCappedFile(path)
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return mode, false
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return mode, false
	}
	if s, ok := jsonStringSetting(doc["mode"]); ok && knownRunMode(s) {
		mode = s
	}
	var on bool
	if json.Unmarshal(doc["workspaceTrustEnabled"], &on) == nil && on {
		trust = true
	}
	return mode, trust
}

func knownRunMode(s string) bool {
	switch s {
	case "ask_every_time", "yolo", "yolo_with_sandbox", "smart_auto", "smart_auto_with_sandbox", "full_yolo":
		return true
	}
	return false
}

func readApproval(path string) string {
	raw, err := readCappedFile(path)
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return ""
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	s, _ := jsonStringSetting(doc["approvalMode"])
	switch s {
	case "manual", "unrestricted":
		return s
	}
	return ""
}

func workspaceTrusted(dir, workspace string) bool {
	if dir == "" || workspace == "" {
		return false
	}
	raw, err := readCappedFile(filepath.Join(dir, "workspace-trust.json"))
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return false
	}
	var doc struct {
		Trusted []struct {
			HostID string `json:"hostId"`
			Path   string `json:"path"`
		} `json:"trusted"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return false
	}
	want, err := filepath.EvalSymlinks(workspace)
	if err != nil {
		return false
	}
	want = filepath.Clean(want)
	for _, t := range doc.Trusted {
		if t.HostID != "local" || t.Path == "" {
			continue
		}
		root, err := filepath.EvalSymlinks(t.Path)
		if err != nil {
			continue
		}
		root = filepath.Clean(root)
		if want == root || strings.HasPrefix(want, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// maxReadFile is the most a settings or memory file may contribute. One
// extra byte tells a truncated read from a file that is too big.
const maxReadFile = 1 << 20

// readCappedFile reads a regular file and nothing else. A symlink, a
// directory or a fifo is refused before it is opened. The read stops at
// maxReadFile+1 bytes.
func readCappedFile(path string) ([]byte, error) {
	if path == "" {
		return nil, os.ErrNotExist
	}
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	return io.ReadAll(io.LimitReader(f, maxReadFile+1))
}

func (n *Node) moltenPushPermit(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, session, client string, mode rpc.ExecMode) error {
	if b == nil || b.Profile.Permit.Session == "" || b.Profile.Permit.Accepted == "" {
		return protocol.NewError(protocol.CodeUnsupported, "new chat: this Cursor cannot set session permissions; nothing was sent")
	}
	var ans map[string]json.RawMessage
	err := cl.Call(ctx, rpc.PushPermissions(), rpc.PermitRequest{SessionID: session, ClientID: client, Mode: mode}, &ans)
	if err != nil {
		return err
	}
	if !rawBool(ans[b.Profile.Permit.Accepted]) {
		return errors.New("permissions not accepted")
	}
	return nil
}

func (n *Node) moltenSetTitle(ctx context.Context, cl *rpc.Client, b *adapters.Bundle, session, prompt string) error {
	if b == nil || b.Profile.Title.Session == "" {
		return nil
	}
	title := moltenSessionTitle(prompt)
	if title == "" {
		return nil
	}
	return cl.Call(ctx, rpc.SetSessionTitle(), rpc.TitleRequest{SessionID: session, Title: title}, nil)
}

// moltenSessionTitle is the title the Agents window sets at once: the first
// non-empty line of the prompt, cut at 48 runes.
func moltenSessionTitle(prompt string) string {
	line := ""
	for _, part := range strings.Split(prompt, "\n") {
		part = strings.TrimSpace(strings.TrimRight(part, "\r"))
		if part != "" {
			line = part
			break
		}
	}
	r := []rune(line)
	if len(r) > 48 {
		return string(r[:45]) + "..."
	}
	return line
}
