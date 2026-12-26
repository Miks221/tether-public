package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/kiro"
	"github.com/Miks221/tether-public/internal/protocol"
)

// openTestUser makes a home folder with a project in it, the way a
// default workspace such as ~/Documents/Workspace is laid out.
func openTestUser(t *testing.T) (user, project string) {
	t.Helper()
	user = t.TempDir()
	t.Setenv("HOME", user)
	t.Setenv("USERPROFILE", user)
	project = filepath.Join(user, "Documents", "Main")
	if err := os.MkdirAll(project, 0o700); err != nil {
		t.Fatal(err)
	}
	return user, project
}

func TestOpenNeedsAFolderOrTheDefault(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	opened := 0
	restore := codex.OpenNewThread
	codex.OpenNewThread = func(string) error { opened++; return nil }
	t.Cleanup(func() { codex.OpenNewThread = restore })
	n.kiro.open = func(context.Context, string) error { opened++; return nil }
	for _, action := range []string{"cursor.open", "codex.open", "kiro.open"} {
		for _, args := range []json.RawMessage{nil, json.RawMessage(`{}`), json.RawMessage(`{"path":""}`)} {
			_, err := n.Do(context.Background(), Caller{}, action, args)
			wantCode(t, err, protocol.CodeBadRequest, "[workspace] default is not set")
		}
	}
	if opened != 0 {
		t.Fatalf("opened %d times without a folder", opened)
	}
}

func TestCodexOpenShowsANewDraft(t *testing.T) {
	user, project := openTestUser(t)
	n := newCodexNode(t, codexTestHome(t))
	var got []string
	restore := codex.OpenNewThread
	codex.OpenNewThread = func(dir string) error { got = append(got, dir); return nil }
	t.Cleanup(func() { codex.OpenNewThread = restore })

	n.cfg.Workspace.Default = project
	res, err := doCodex(t, n, "codex.open", map[string]any{})
	if err != nil || string(res) != `{"done":true,"path":`+jsonString(project)+`}` || len(got) != 1 || got[0] != project {
		t.Fatalf("default: %s %v %v", res, err, got)
	}
	other := filepath.Join(user, "src", "other")
	if err := os.MkdirAll(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := doCodex(t, n, "codex.open", map[string]any{"path": other + string(filepath.Separator)}); err != nil || len(got) != 2 || got[1] != other {
		t.Fatalf("a folder given: %v %v", err, got)
	}
	// the same folders codex.conversation.new refuses, the default too
	ssh := filepath.Join(user, ".ssh")
	if err := os.MkdirAll(ssh, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{user, ssh, "relative", filepath.Join(user, "missing")} {
		_, err := doCodex(t, n, "codex.open", map[string]any{"path": bad})
		wantCode(t, err, protocol.CodeBadRequest, "workspace")
	}
	n.cfg.Workspace.Default = user
	_, err = doCodex(t, n, "codex.open", map[string]any{})
	wantCode(t, err, protocol.CodeBadRequest, "project folder")
	// .. after a symlink: the folder checked is the one the app would get
	elsewhere := t.TempDir()
	if err := os.MkdirAll(filepath.Join(elsewhere, "a", "b"), 0o700); err == nil && os.MkdirAll(filepath.Join(elsewhere, "a", ".ssh"), 0o700) == nil {
		if link := filepath.Join(user, "src", "x"); os.Symlink(filepath.Join(elsewhere, "a", "b"), link) == nil {
			_, err := doCodex(t, n, "codex.open", map[string]any{"path": link + string(filepath.Separator) + ".." + string(filepath.Separator) + ".ssh"})
			wantCode(t, err, protocol.CodeBadRequest, "workspace")
		}
	}
	if len(got) != 2 {
		t.Fatalf("refused folders were opened: %v", got)
	}

	// a message being delivered keeps the window
	n.cfg.Workspace.Default = project
	n.codex.send <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	_, err = n.Do(ctx, Caller{}, "codex.open", json.RawMessage(`{}`))
	cancel()
	<-n.codex.send
	wantCode(t, err, protocol.CodeUnavailable, "being delivered")

	codex.OpenNewThread = func(string) error { return errors.New("no handler for codex://") }
	_, err = doCodex(t, n, "codex.open", map[string]any{})
	wantCode(t, err, protocol.CodeUnavailable, "could not open the Codex app")

	n.codex.disabled = true
	_, err = doCodex(t, n, "codex.open", map[string]any{})
	wantCode(t, err, protocol.CodeUnsupported, "disabled")
}

func TestKiroOpenUsesKirosCommandLine(t *testing.T) {
	user, project := openTestUser(t)
	n := newCodexNode(t, codexTestHome(t))
	var got []string
	var fail error
	n.kiro.open = func(_ context.Context, dir string) error {
		if fail != nil {
			return fail
		}
		got = append(got, dir)
		return nil
	}

	n.cfg.Workspace.Default = project
	res, err := doCodex(t, n, "kiro.open", nil)
	if err != nil || string(res) != `{"done":true,"path":`+jsonString(project)+`}` || len(got) != 1 || got[0] != project {
		t.Fatalf("default: %s %v %v", res, err, got)
	}
	for _, bad := range []string{user, filepath.Dir(user), "relative", `\\host\share`, n.kiro.paths.Home} {
		_, err := doCodex(t, n, "kiro.open", map[string]any{"path": bad})
		wantCode(t, err, protocol.CodeBadRequest, "workspace")
	}
	if len(got) != 1 {
		t.Fatalf("refused folders were opened: %v", got)
	}

	fail = kiro.ErrBatchCLI
	_, err = doCodex(t, n, "kiro.open", nil)
	wantCode(t, err, protocol.CodeUnavailable, "[kiro] executable must be")
	fail = errors.New("kiro C:\\x: exit status 1: boom")
	_, err = doCodex(t, n, "kiro.open", nil)
	wantCode(t, err, protocol.CodeUnavailable, "Kiro did not open the folder")

	n.kiro.disabled = true
	_, err = doCodex(t, n, "kiro.open", nil)
	wantCode(t, err, protocol.CodeUnsupported, "disabled")
}
