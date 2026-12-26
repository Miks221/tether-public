package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/protocol"
)

func (n *Node) registerDesktopRestarts() {
	n.restartDesktop = n.restartInstalledDesktop
	for action, host := range map[capability.Action]string{
		capability.CodexRestart:       hostCodex,
		capability.KiroRestart:        hostKiro,
		capability.DSHRestart:         hostDSH,
		capability.AntigravityRestart: hostAntigravity,
	} {
		n.Handle(string(action), func(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
			var request map[string]bool
			if json.Unmarshal(args, &request) != nil || len(request) != 1 || !request["confirm"] {
				return nil, protocol.NewError(protocol.CodeBadRequest, "confirm restart of this application")
			}
			if !n.desktopEnabled(host) {
				return nil, protocol.NewError(protocol.CodeUnsupported, "desktop host disabled")
			}
			if !holdAccountAt(acctlock.Path(n.cfg.Paths.State)) {
				return nil, protocol.NewError(protocol.CodeUnavailable, "账号切换或应用重启中，请稍后重试")
			}
			defer releaseAccount()
			if host == hostDSH {
				if !n.dsh.launchMu.TryLock() {
					return nil, protocol.NewError(protocol.CodeUnavailable, "DSH 正在启动")
				}
				defer n.dsh.launchMu.Unlock()
			}
			ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
			defer cancel()
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			process, err := n.restartDesktop(ctx, host)
			if errors.Is(err, os.ErrNotExist) {
				return nil, protocol.NewError(protocol.CodeUnavailable, "找不到受支持的桌面应用，请检查安装位置")
			}
			if err != nil || process.PID <= 0 {
				return nil, protocol.NewError(protocol.CodeUnavailable, "未能确认重启，请检查电脑上的应用状态")
			}
			n.noteHost(host)
			return map[string]any{"restarted": true, "pid": process.PID}, nil
		})
	}
}

func (n *Node) desktopEnabled(host string) bool {
	switch host {
	case hostCodex:
		return !n.codex.disabled
	case hostKiro:
		return !n.kiro.disabled
	case hostDSH:
		return !n.dsh.disabled
	case hostAntigravity:
		return n.ag != nil && n.ag.enabled
	}
	return false
}

func (n *Node) restartInstalledDesktop(ctx context.Context, host string) (launch.Process, error) {
	if testing.Testing() {
		return launch.Process{}, os.ErrPermission
	}
	var executable string
	switch host {
	case hostKiro:
		executable = kiroDesktop(n.kiro.paths.Executable)
	case hostDSH:
		executable = n.dsh.paths.Executable
		switch strings.ToLower(filepath.Base(executable)) {
		case "dsh desktop.app", "dsh desktop beta.app", "dsh next.app", "dsh next.exe", "dsh desktop.exe", "dsh desktop beta.exe", "dsh.exe":
		default:
			return launch.Process{}, os.ErrNotExist
		}
	case hostCodex:
		executable = installedDesktop("Codex")
	case hostAntigravity:
		executable = installedDesktop("Antigravity")
	}
	if !filepath.IsAbs(executable) {
		return launch.Process{}, os.ErrNotExist
	}
	switch runtime.GOOS {
	case "darwin":
		if filepath.Ext(executable) != ".app" {
			return launch.Process{}, os.ErrNotExist
		}
		contents := filepath.Join(executable, "Contents")
		raw, err := exec.CommandContext(ctx, "/usr/bin/plutil", "-extract", "CFBundleExecutable", "raw", "-o", "-", filepath.Join(contents, "Info.plist")).Output()
		name := strings.TrimSpace(string(raw))
		if err != nil || name == "" || name == "." || name == ".." || filepath.Base(name) != name {
			return launch.Process{}, os.ErrNotExist
		}
		executable = filepath.Join(contents, "MacOS", name)
	case "windows":
		if !strings.EqualFold(filepath.Ext(executable), ".exe") {
			return launch.Process{}, os.ErrNotExist
		}
	default:
		return launch.Process{}, os.ErrNotExist
	}
	info, err := os.Stat(executable)
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS == "darwin" && info.Mode().Perm()&0111 == 0) {
		return launch.Process{}, os.ErrNotExist
	}
	app := launch.New(launch.Options{Executable: executable, GracefulOnly: true})
	if err := ctx.Err(); err != nil {
		return launch.Process{}, err
	}
	return app.Restart(ctx)
}

func kiroDesktop(path string) string {
	if path == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if runtime.GOOS == "windows" {
		if strings.EqualFold(filepath.Base(path), "kiro.cmd") && strings.EqualFold(filepath.Base(filepath.Dir(path)), "bin") {
			return filepath.Join(filepath.Dir(filepath.Dir(path)), "Kiro.exe")
		}
		if strings.EqualFold(filepath.Base(path), "Kiro.exe") {
			return path
		}
	} else if runtime.GOOS == "darwin" {
		for dir := filepath.Clean(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if filepath.Base(dir) == "Kiro.app" {
				return dir
			}
		}
	}
	return ""
}

func installedDesktop(name string) string {
	var roots []string
	var relative string
	switch runtime.GOOS {
	case "darwin":
		roots = []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots, filepath.Join(home, "Applications"))
		}
		relative = name + ".app"
	case "windows":
		roots = []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "Programs"), os.Getenv("ProgramFiles")}
		relative = filepath.Join(name, name+".exe")
	}
	for _, root := range roots {
		path := filepath.Join(root, relative)
		if _, err := os.Stat(path); filepath.IsAbs(path) && err == nil {
			return path
		}
	}
	return ""
}
