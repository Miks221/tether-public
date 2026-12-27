//go:build !windows

package codex

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestSharedAppServerCLI(t *testing.T) {
	binary := os.Getenv("TETHER_CODEX_SHARED_TEST_CLI")
	if binary == "" {
		t.Skip("set TETHER_CODEX_SHARED_TEST_CLI to test an isolated daemon")
	}
	root, err := os.MkdirTemp("/tmp", "tether-shared-cli-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	home := filepath.Join(root, "home")
	project := filepath.Join(root, "project")
	for _, directory := range []string{home, project} {
		if err := os.Mkdir(directory, 0700); err != nil {
			t.Fatal(err)
		}
	}
	config := `model = "fixture"
model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
wire_api = "responses"
base_url = "http://127.0.0.1:9/v1"
request_max_retries = 2
stream_max_retries = 2
`
	if err := os.WriteFile(filepath.Join(home, "config.toml"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	daemon := func(action string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		command := exec.CommandContext(ctx, binary, "app-server", "daemon", action)
		command.Dir = project
		command.Env = []string{"HOME=" + root, "CODEX_HOME=" + home, "PATH=/usr/bin:/bin:/usr/sbin:/sbin", "TMPDIR=/tmp"}
		output, err := command.CombinedOutput()
		if err != nil {
			t.Logf("isolated daemon %s: %s", action, output)
		}
		return err
	}
	if err := daemon("start"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := daemon("stop"); err != nil {
			t.Error(err)
		}
	})
	paths := Paths{Home: home, Executable: binary}
	owner, run, err := startShared(t.Context(), paths, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { owner.Kill(); <-owner.Done() })
	if err := owner.initialize(run, true); err != nil {
		t.Fatal(err)
	}
	params := map[string]any{"cwd": project, "runtimeWorkspaceRoots": []string{project}}
	policy, _ := executionFor("full")
	policy.applyThread(params, false)
	response, err := owner.call(run, "thread/start", params)
	if err != nil {
		t.Fatal(err)
	}
	var started threadReply
	if err := json.Unmarshal(response, &started); err != nil || !ValidID(started.Thread.ID) {
		t.Fatal("isolated daemon did not create a thread", err)
	}
	response, err = owner.call(run, "turn/start", map[string]any{"threadId": started.Thread.ID, "input": TurnInput("synthetic closed-loopback request", nil), "approvalPolicy": policy.approval, "approvalsReviewer": policy.reviewer, "sandboxPolicy": policy.sandbox()})
	if err != nil {
		t.Fatal(err)
	}
	var startedTurn struct {
		Turn struct{ ID string } `json:"turn"`
	}
	if err := json.Unmarshal(response, &startedTurn); err != nil || startedTurn.Turn.ID == "" {
		t.Fatal("isolated daemon did not start a turn", err)
	}
	thread := Thread{ID: started.Thread.ID, Cwd: project, Rollout: started.Thread.Path}
	confirmed, err := SteerShared(run, paths, thread, startedTurn.Turn.ID, "synthetic second-client input", TurnOptions{Execution: "full", Model: "fixture"})
	if err != nil || confirmed != startedTurn.Turn.ID {
		t.Fatal("second client could not steer the shared turn", err)
	}
	if _, err := owner.call(run, "thread/read", map[string]any{"threadId": thread.ID}); err != nil {
		t.Fatal("closing the steering client affected its owner", err)
	}
	if err := InterruptShared(run, paths, thread.ID, startedTurn.Turn.ID); err != nil {
		t.Fatal("second client could not interrupt the shared turn", err)
	}
	if _, err := owner.call(run, "thread/read", map[string]any{"threadId": thread.ID}); err != nil {
		t.Fatal("closing the interrupt client affected its owner", err)
	}
}
