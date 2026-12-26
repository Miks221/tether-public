package node

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/protocol"
)

// writeDSHSession lays out one saved DSH session the way DSH does, one zstd
// frame per appended line, from the dsh package's sample events.
func writeDSHSession(t *testing.T, home, id string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "dsh", "testdata", "session.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, "sessions", "--work-app--", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	head, _ := json.Marshal(map[string]any{"type": "session", "version": 4, "id": id, "createdAt": 900, "cwd": filepath.Join(home, "work")})
	packed := enc.EncodeAll(append(head, '\n'), nil)
	for _, e := range doc.Events {
		packed = enc.EncodeAll(append(append([]byte{}, e...), '\n'), packed)
	}
	if err := os.WriteFile(filepath.Join(dir, "session.v4.jsonl.zstd"), packed, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestDSHOfflineListAndRead(t *testing.T) {
	n, _ := startDSHNode(t, false)
	writeDSHSession(t, n.dsh.paths.Home, dshSess)

	res, err := doCodex(t, n, "dsh.conversations.list", map[string]any{})
	if err != nil || !strings.Contains(string(res), dshSess) || !strings.Contains(string(res), `"offline":true`) || !strings.Contains(string(res), `"title":"Build"`) {
		t.Fatalf("offline list %s %v", res, err)
	}
	res, err = doCodex(t, n, "dsh.conversation.read", map[string]any{"id": dshSess})
	if err != nil || !strings.Contains(string(res), `"offline":true`) || !strings.Contains(string(res), "hi there") {
		t.Fatalf("offline read %s %v", res, err)
	}
	_, err = doCodex(t, n, "dsh.conversation.read", map[string]any{"id": "session-99999999-9999-4999-8999-999999999999"})
	if !isCode(err, protocol.CodeUnavailable) || !strings.Contains(err.Error(), "DSH history unavailable") {
		t.Fatalf("missing session: %v", err)
	}

	dialDSH(t, n, dsh.BridgeProtocol)
	waitFor(t, 2*time.Second, func() bool { return n.dshBridge() != nil })
	res, err = doCodex(t, n, "dsh.conversation.read", map[string]any{"id": dshSess})
	if err != nil || !strings.Contains(string(res), `"offline":false`) {
		t.Fatalf("live read %s %v", res, err)
	}
}

// stubDSHLaunch swaps the launcher for one that reports each start on the
// returned channel and answers with err.
func stubDSHLaunch(t *testing.T, err error, wait time.Duration) chan string {
	t.Helper()
	prevLaunch, prevWait, prevPoll, prevUp := dshLaunch, dshLaunchWait, dshLaunchPoll, dshAppUp
	t.Cleanup(func() { dshLaunch, dshLaunchWait, dshLaunchPoll, dshAppUp = prevLaunch, prevWait, prevPoll, prevUp })
	started := make(chan string, 4)
	dshLaunch = func(exe string) error { started <- exe; return err }
	dshLaunchWait, dshLaunchPoll = wait, 10*time.Millisecond
	dshAppUp = func(string) bool { return false }
	return started
}

func TestDSHSendOpensDSH(t *testing.T) {
	n, logs := startDSHNode(t, false)
	installDSHBundle(t, n)
	started := stubDSHLaunch(t, nil, 5*time.Second)

	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": "bad", "text": "x"}); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("bad id: %v", err)
	}
	select {
	case <-started:
		t.Fatal("a refused request opened DSH")
	default:
	}

	type out struct {
		res json.RawMessage
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "wake-token"})
		done <- out{res, err}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("send did not open DSH")
	}
	b := dialDSH(t, n, dsh.BridgeProtocol)
	got := <-done
	if got.err != nil || !strings.Contains(b.opsJoined(), "wake-token") {
		t.Fatalf("send after start %s %v ops %s", got.res, got.err, b.opsJoined())
	}
	if !strings.Contains(logs.String(), "dsh started") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestDSHStartFailures(t *testing.T) {
	n, _ := startDSHNode(t, false)
	installDSHBundle(t, n)
	started := stubDSHLaunch(t, nil, 200*time.Millisecond)
	_, err := doCodex(t, n, "dsh.conversation.new", map[string]any{"workspace": n.dsh.paths.Home, "text": "x"})
	if !isCode(err, protocol.CodeUnavailable) || !strings.Contains(err.Error(), "DSH did not start in time") || len(started) != 1 {
		t.Fatalf("no bridge after start: %v", err)
	}

	dshLaunch = func(string) error { return errors.New("no app") }
	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "x"}); err == nil || !strings.Contains(err.Error(), "could not start DSH") {
		t.Fatalf("launch failed: %v", err)
	}

	// a process that is up with a stale bridge needs a restart, not a start
	dshAppUp = func(string) bool { return true }
	dshLaunch = func(string) error { t.Error("launched with DSH up"); return nil }
	if _, err := doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "x"}); err == nil || !strings.Contains(err.Error(), dshBridgeStale) {
		t.Fatalf("stale: %v", err)
	}
}
