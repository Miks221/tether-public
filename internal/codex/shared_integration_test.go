//go:build !windows

package codex

import (
	"context"
	"encoding/json"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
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
	release := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		select {
		case <-request.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); upstream.Close() })
	config := `model = "fixture"
model_provider = "fixture"
[model_providers.fixture]
name = "Fixture"
wire_api = "responses"
base_url = "` + upstream.URL + `/v1"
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
	testSharedQueue(t, run, owner, paths, thread)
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

func testSharedQueue(t *testing.T, ctx context.Context, owner *FirstTurn, paths Paths, thread Thread) {
	t.Helper()
	call := func(request QueueRequest) QueueResult {
		request.Options.Execution = "full"
		result, err := SharedQueue(ctx, paths, thread, request)
		if err != nil {
			t.Fatalf("shared queue %s: %v", request.Action, err)
		}
		return result
	}
	first, err := owner.enqueue(ctx, thread.ID, "from desktop", nil)
	if err != nil {
		t.Fatal(err)
	}
	rows := call(QueueRequest{}).Rows
	if len(rows) != 1 || rows[0].ID != first || !rows[0].Editable || rows[0].Text != "from desktop" {
		t.Fatal("desktop input not reflected")
	}
	path := filepath.Join(thread.Cwd, "fixture.png")
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := png.Encode(file, image.NewRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		file.Close()
		t.Fatal(err)
	}
	if err := file.Close(); err != nil {
		t.Fatal(err)
	}
	second := call(QueueRequest{Action: "add", Text: "from tether", Options: TurnOptions{Images: []string{path}}}).SubmissionID
	call(QueueRequest{Action: "edit", ID: first, Text: "updated", Expected: "from desktop"})
	call(QueueRequest{Action: "move", ID: second, Position: 1})
	rows, err = owner.queueRows(ctx, thread.ID)
	if err != nil || len(rows) != 2 || rows[0].ID != second || rows[0].Editable || rows[0].Text != "from tether [图片]" || rows[1].ID != first || rows[1].Text != "updated" {
		t.Fatal("desktop did not see changes", err)
	}
	call(QueueRequest{Action: "cancel", ID: first})
	if _, err := owner.call(ctx, "thread/queue/delete", map[string]string{"threadId": thread.ID, "queuedSubmissionId": second}); err != nil {
		t.Fatal(err)
	}
	if len(call(QueueRequest{}).Rows) != 0 {
		t.Fatal("cancelled input still visible")
	}
}
