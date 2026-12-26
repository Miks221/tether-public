package node

import (
	"context"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestKiroDesktopPath(t *testing.T) {
	root := t.TempDir()
	var command, want string
	switch runtime.GOOS {
	case "darwin":
		want = filepath.Join(root, "Kiro.app")
		command = filepath.Join(want, "Contents", "Resources", "app", "bin", "code")
	case "windows":
		want = filepath.Join(root, "Kiro.exe")
		command = filepath.Join(root, "bin", "kiro.cmd")
	}
	if got := kiroDesktop(command); got != want {
		t.Fatalf("desktop %q, want %q", got, want)
	}
	if kiroDesktop(filepath.Join(root, "Other.app", "bin", "other.cmd")) != "" || kiroDesktop("") != "" {
		t.Fatal("unrecognized application path")
	}
}

func TestDesktopRestarts(t *testing.T) {
	node, _ := newTestNode(t)
	node.codex.disabled, node.dsh.disabled, node.kiro.disabled, node.ag.enabled = false, false, false, true
	var calls []string
	node.restartDesktop = func(ctx context.Context, host string) (launch.Process, error) {
		if _, bounded := ctx.Deadline(); !bounded || !accountBusy() {
			t.Fatal("unbounded or unlocked restart")
		}
		calls = append(calls, host)
		return launch.Process{PID: 234}, nil
	}
	for _, host := range []string{"codex", "kiro", "dsh", "antigravity"} {
		action := host + ".restart"
		before := len(calls)
		for _, invalid := range []string{`{}`, `null`, `{"confirm":false}`, `{"path":"/tmp/other","confirm":true}`, `{"confirm":true,"extra":true}`} {
			if _, err := call(t, node, action, invalid); code(err) != protocol.CodeBadRequest {
				t.Fatalf("%s request %s: %v", action, invalid, err)
			}
		}
		result, err := call(t, node, action, `{"confirm":true}`)
		if err != nil || len(calls) != before+1 || calls[before] != host || result.(map[string]any)["restarted"] != true {
			t.Fatalf("%s: %v %v %v", host, calls, result, err)
		}
	}
	if !holdAccount() {
		t.Fatal("restart kept switch lock")
	}
	_, err := call(t, node, "codex.restart", `{"confirm":true}`)
	releaseAccount()
	if code(err) != protocol.CodeUnavailable || len(calls) != 4 {
		t.Fatal("restart during switch")
	}
	node.kiro.disabled = true
	if _, err := call(t, node, "kiro.restart", `{"confirm":true}`); code(err) != protocol.CodeUnsupported || len(calls) != 4 {
		t.Fatal("disabled host restarted")
	}
	node.restartDesktop = func(context.Context, string) (launch.Process, error) {
		return launch.Process{}, errors.New("private-path")
	}
	if _, err := call(t, node, "dsh.restart", `{"confirm":true}`); code(err) != protocol.CodeUnavailable || strings.Contains(err.Error(), "private-path") {
		t.Fatalf("unexpected failure: %v", err)
	}
}
