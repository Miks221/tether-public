//go:build !windows

package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func sharedFixture(t *testing.T, handler func(*websocket.Conn, rpcMessage)) Paths {
	t.Helper()
	home, err := os.MkdirTemp("/tmp", "tether-shared-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	directory := filepath.Join(home, "app-server-control")
	if err := os.Mkdir(directory, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(directory, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		connection, err := websocket.Accept(writer, request, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer connection.CloseNow()
		for {
			_, payload, err := connection.Read(t.Context())
			if err != nil {
				return
			}
			var message rpcMessage
			if err := json.Unmarshal(payload, &message); err != nil {
				t.Error(err)
				return
			}
			if message.Method == "initialize" {
				sharedWrite(t, connection, map[string]any{"id": message.ID, "result": map[string]any{"userAgent": "synthetic shared server"}})
			} else if message.Method != "initialized" {
				handler(connection, message)
			}
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close(); listener.Close() })
	return Paths{Home: home}
}

func sharedWrite(t *testing.T, connection *websocket.Conn, value any) {
	t.Helper()
	payload, err := json.Marshal(value)
	if err != nil {
		t.Error(err)
		return
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := connection.Write(ctx, websocket.MessageText, payload); err != nil {
		t.Error(err)
	}
}

func TestSharedAppServerTurnIsolation(t *testing.T) {
	for _, early := range []bool{false, true} {
		name := "approval"
		if early {
			name = "early-completion"
		}
		t.Run(name, func(t *testing.T) {
			var approvals atomic.Int32
			var decisions atomic.Int32
			paths := sharedFixture(t, func(connection *websocket.Conn, request rpcMessage) {
				result := func(value any) { sharedWrite(t, connection, map[string]any{"id": request.ID, "result": value}) }
				completed := func(thread, turn string) {
					sharedWrite(t, connection, map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": thread, "turn": map[string]any{"id": turn, "status": "completed"}}})
				}
				switch request.Method {
				case "thread/start":
					result(map[string]any{"thread": map[string]any{"id": idB}, "approvalPolicy": "on-request", "approvalsReviewer": "user", "sandbox": map[string]any{"type": "workspaceWrite", "networkAccess": false, "writableRoots": []string{}}})
				case "turn/start":
					completed(idC, "other-turn")
					completed(idB, "old-turn")
					sharedWrite(t, connection, map[string]any{"id": "settled-early", "method": "item/commandExecution/requestApproval", "params": map[string]string{"threadId": idB, "turnId": "shared-turn"}})
					sharedWrite(t, connection, map[string]any{"method": "serverRequest/resolved", "params": map[string]string{"threadId": idB, "requestId": "settled-early"}})
					if early {
						completed(idB, "shared-turn")
					}
					result(map[string]any{"turn": map[string]any{"id": "shared-turn", "status": "inProgress"}})
					if early {
						return
					}
					sharedWrite(t, connection, map[string]any{"id": "foreign", "method": "item/commandExecution/requestApproval", "params": map[string]string{"threadId": idC, "turnId": "other-turn"}})
					for _, method := range []string{"item/commandExecution/requestApproval", "item/fileChange/requestApproval", RequestUserInput, "unknown/request"} {
						for _, turn := range []string{"", "old-turn"} {
							sharedWrite(t, connection, map[string]any{"id": "foreign-turn", "method": method, "params": map[string]string{"threadId": idB, "turnId": turn}})
						}
					}
					sharedWrite(t, connection, map[string]any{"id": "own", "method": "item/commandExecution/requestApproval", "params": map[string]string{"threadId": idB, "turnId": "shared-turn", "command": "synthetic check"}})
				case "":
					if request.ID == nil || string(*request.ID) != `"own"` {
						t.Error("answered another client's approval")
						return
					}
					approvals.Add(1)
					completed(idB, "shared-turn")
				default:
					t.Error("unexpected shared request", request.Method)
				}
			})
			turn, err := StartFirstTurn(t.Context(), paths, t.TempDir(), "synthetic shared request", TurnOptions{Decide: func(context.Context, string, string, json.RawMessage) (any, error) {
				decisions.Add(1)
				return map[string]any{"decision": "decline"}, nil
			}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !turn.Shared() {
				t.Fatal("created an independent app-server")
			}
			waitDone(t, turn)
			if _, err := turn.Result(); err != nil {
				t.Fatal(err)
			}
			if !early && approvals.Load() != 1 {
				t.Fatal("own approval was not delivered")
			}
			if decisions.Load() != approvals.Load() {
				t.Fatal("a resolved or foreign approval was displayed")
			}
			client, _, err := startShared(t.Context(), paths, time.Second)
			if err != nil {
				t.Fatal("shared server was closed with the turn", err)
			}
			if err := client.initialize(t.Context(), true); err != nil {
				t.Fatal(err)
			}
			client.Kill()
			waitDone(t, client)
		})
	}
}

func TestSharedAppServerSteerPolicy(t *testing.T) {
	for _, mode := range []string{"standard", "full", "network", "auto"} {
		t.Run(mode, func(t *testing.T) {
			project := t.TempDir()
			rollout := filepath.Join(project, "rollout.jsonl")
			if err := os.WriteFile(rollout, nil, 0600); err != nil {
				t.Fatal(err)
			}
			var steers atomic.Int32
			paths := sharedFixture(t, func(connection *websocket.Conn, request rpcMessage) {
				switch request.Method {
				case "thread/resume":
					var args map[string]any
					if json.Unmarshal(request.Params, &args) != nil || len(args) != 2 || args["threadId"] != idB || args["excludeTurns"] != true {
						t.Error("shared steer changed runtime settings")
					}
					policy, _ := executionFor(mode)
					sharedWrite(t, connection, map[string]any{"id": request.ID, "result": map[string]any{"thread": map[string]any{"id": idB, "path": rollout}, "cwd": project, "runtimeWorkspaceRoots": []string{project}, "approvalPolicy": policy.approval, "approvalsReviewer": policy.reviewer, "sandbox": policy.sandbox()}})
				case "turn/steer":
					steers.Add(1)
					sharedWrite(t, connection, map[string]any{"id": request.ID, "result": map[string]string{"turnId": "active"}})
				default:
					t.Error("unexpected RPC", request.Method)
				}
			})
			_, err := SteerShared(t.Context(), paths, Thread{ID: idB, Cwd: project, Rollout: rollout}, "active", "synthetic guest input", TurnOptions{Execution: "standard"})
			if mode == "standard" {
				if err != nil || steers.Load() != 1 {
					t.Fatal("compatible input not delivered", err)
				}
			} else if !errors.Is(err, ErrSteerOptions) || steers.Load() != 0 {
				t.Fatal("guest input entered elevated turn", err)
			}
		})
	}
}

func TestSharedAppServerSocketLink(t *testing.T) {
	paths := sharedFixture(t, func(*websocket.Conn, rpcMessage) {})
	directory := filepath.Join(paths.Home, "app-server-control")
	socket := filepath.Join(directory, "app-server-control.sock")
	link := filepath.Join(directory, "control-link.sock")
	if err := os.Symlink(socket, link); err != nil {
		t.Fatal(err)
	}
	want, err := filepath.EvalSymlinks(socket)
	if err != nil {
		t.Fatal(err)
	}
	if resolved, err := sharedSocket(link); err != nil || resolved != want {
		t.Fatalf("protected daemon link refused: %s %v", resolved, err)
	}
	if err := os.Chmod(directory, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := sharedSocket(link); !errors.Is(err, errPeer) {
		t.Fatal("unsafe linked endpoint accepted", err)
	}
}

func TestSharedSteerSettingsAndOwner(t *testing.T) {
	for _, scenario := range []string{"same", "model", "effort", "owner", "approval", "question"} {
		t.Run(scenario, func(t *testing.T) {
			project := t.TempDir()
			rollout := filepath.Join(project, "rollout.jsonl")
			if err := os.WriteFile(rollout, nil, 0600); err != nil {
				t.Fatal(err)
			}
			var steers atomic.Int32
			paths := sharedFixture(t, func(connection *websocket.Conn, request rpcMessage) {
				switch request.Method {
				case "thread/resume":
					if scenario == "owner" {
						sharedWrite(t, connection, map[string]any{"id": request.ID, "error": map[string]any{"code": -32600, "message": "thread " + idB + " already has an active writer"}})
						return
					}
					flags := map[string][]string{"approval": {"waitingOnApproval"}, "question": {"waitingOnUserInput"}}
					policy, _ := executionFor("full")
					sharedWrite(t, connection, map[string]any{"id": request.ID, "result": map[string]any{
						"thread": map[string]any{"id": idB, "path": rollout, "status": map[string]any{"type": "active", "activeFlags": flags[scenario]}},
						"cwd":    project, "model": "provider/model", "reasoningEffort": "xhigh",
						"approvalPolicy": policy.approval, "approvalsReviewer": policy.reviewer, "sandbox": policy.sandbox(),
					}})
				case "turn/steer":
					steers.Add(1)
					sharedWrite(t, connection, map[string]any{"id": request.ID, "result": map[string]string{"turnId": "active"}})
				default:
					t.Error("unexpected RPC", request.Method)
				}
			})
			options := TurnOptions{Execution: "full", Model: "provider/model", Effort: "xhigh"}
			want := ErrSteerOptions
			switch scenario {
			case "same":
				want = nil
			case "model":
				options.Model = "provider/other"
			case "effort":
				options.Effort = "high"
			case "owner":
				want = ErrActiveWriter
			}
			turn, err := SteerShared(t.Context(), paths, Thread{ID: idB, Cwd: project, Rollout: rollout}, "active", "synthetic input", options)
			if !errors.Is(err, want) || (want == nil && (turn != "active" || steers.Load() != 1)) || (want != nil && steers.Load() != 0) {
				t.Fatal("incorrect live input decision", turn, err, steers.Load())
			}
		})
	}
}

func TestSharedAppServerRejectsUnsafeSocket(t *testing.T) {
	paths := sharedFixture(t, func(*websocket.Conn, rpcMessage) {})
	if err := os.Chmod(filepath.Join(paths.Home, "app-server-control"), 0777); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startAppServer(t.Context(), paths, t.TempDir(), time.Second); !errors.Is(err, errPeer) {
		t.Fatalf("unsafe socket fell back to another process: %v", err)
	}
}
