package node

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
	"github.com/Miks221/tether-public/internal/update"
)

func restoreUpdateBuild(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		update.SetPublisherKeys("")
		update.SetSerial("")
	})
}

type signedRel struct {
	url  string
	key  string
	dist string
	hits *atomic.Int32
}

func startSignedRel(t *testing.T) *signedRel {
	t.Helper()
	restoreUpdateBuild(t)
	dir := t.TempDir()
	key := filepath.Join(dir, "release.key")
	pub, err := update.Keygen(key)
	if err != nil {
		t.Fatal(err)
	}
	update.SetPublisherKeys(pub)
	update.SetSerial("1")
	dist := filepath.Join(dir, "dist")
	if err := os.Mkdir(dist, 0o700); err != nil {
		t.Fatal(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/manifest.json" {
			hits.Add(1)
		}
		http.FileServer(http.Dir(dist)).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return &signedRel{url: srv.URL + "/", key: key, dist: dist, hits: &hits}
}

func (s *signedRel) put(t *testing.T, body []byte, serial int64) {
	t.Helper()
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if err := os.WriteFile(filepath.Join(s.dist, name), body, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := update.Sign(s.key, "0.9.0", serial, s.dist, time.Now()); err != nil {
		t.Fatal(err)
	}
}

func serveSigned(t *testing.T, body []byte, serial int64) (string, *atomic.Int32) {
	t.Helper()
	s := startSignedRel(t)
	s.put(t, body, serial)
	return s.url, s.hits
}

func probeByBody(m map[string]int64) update.Command {
	return func(_ context.Context, name string, _ []string, _ []string) ([]byte, error) {
		b, err := os.ReadFile(name)
		if err != nil {
			return nil, err
		}
		serial, ok := m[string(b)]
		if !ok {
			return nil, errors.New("probe")
		}
		return []byte(`{"version":"0.9.0","serial":` + strconv.FormatInt(serial, 10) + `}`), nil
	}
}

func collectUpdateStates(t *testing.T, sub *Sub, until string, limit time.Duration) []string {
	t.Helper()
	var out []string
	deadline := time.After(limit)
	for {
		select {
		case ev, ok := <-sub.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type != protocol.EventUpdateChanged {
				continue
			}
			var payload struct {
				Update updateView `json:"update"`
			}
			if json.Unmarshal(ev.Data, &payload) != nil {
				continue
			}
			out = append(out, payload.Update.State)
			if payload.Update.State == until {
				return out
			}
		case <-deadline:
			t.Fatalf("states %v, want %s", out, until)
		}
	}
}

func hasState(states []string, want string) bool {
	for _, s := range states {
		if s == want {
			return true
		}
	}
	return false
}

func writeExe(t *testing.T) string {
	t.Helper()
	exe := filepath.Join(t.TempDir(), "tether")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func viewOf(t *testing.T, raw any) updateView {
	t.Helper()
	v, ok := raw.(updateView)
	if !ok {
		t.Fatalf("view %T", raw)
	}
	return v
}

func waitUpdate(t *testing.T, n *Node, want string) updateView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var v updateView
	for time.Now().Before(deadline) {
		raw, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		v = viewOf(t, raw)
		if v.State == want {
			return v
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("state %q, want %q (err %s)", v.State, want, v.Error)
	return v
}

func TestNodeUpdateWaitsIdle(t *testing.T) {
	rel := startSignedRel(t)
	rel.put(t, []byte("new-binary"), 9)
	n, _ := newTestNode(t)
	var exited atomic.Int32
	n.exit = func(code int) { exited.Store(int32(code)) }
	exe := writeExe(t)
	n.upd.bases = []string{rel.url}
	n.upd.exe = exe
	n.upd.poll = 20 * time.Millisecond
	n.upd.refreshEvery = 0
	n.upd.run = probeByBody(map[string]int64{"new-binary": 9})
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	if v := waitUpdate(t, n, "idle"); !v.Available || v.Latest != "0.9.0" || v.LatestSerial != 9 {
		t.Fatalf("check %+v", v)
	}

	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	if hard, soft := n.updateBusy(); hard || !soft {
		t.Fatalf("generating should be soft-busy, hard=%v soft=%v", hard, soft)
	}
	n.mu.Lock()
	n.generating["c"] = false
	n.mu.Unlock()
	n.br.mu.Lock()
	n.br.conns[1] = &bridgeConn{state: BridgeState{Asks: []CursorAsk{{Conversation: "c"}}}}
	n.br.mu.Unlock()
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("a question is not a reason to wait")
	}
	n.br.mu.Lock()
	delete(n.br.conns, 1)
	n.br.mu.Unlock()
	n.hq.mu.Lock()
	n.hq.awaiting["c"] = time.Now()
	n.hq.mu.Unlock()
	if hard, _ := n.updateBusy(); !hard {
		t.Fatal("a delivery in flight should hold the update")
	}
	n.hq.mu.Lock()
	delete(n.hq.awaiting, "c")
	n.hq.mu.Unlock()
	n.beginCreate()
	if hard, _ := n.updateBusy(); !hard {
		t.Fatal("creating should hold the update")
	}
	n.endCreate()

	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	if _, err := n.Do(context.Background(), Caller{}, "node.update.apply", json.RawMessage(`{"wait":"200ms"}`)); err != nil {
		t.Fatal(err)
	}
	states := collectUpdateStates(t, sub, "restarting", 5*time.Second)
	if !hasState(states, "waiting-idle") || !hasState(states, "staged") {
		t.Fatalf("soft-busy apply states %v", states)
	}
	deadline := time.Now().Add(5 * time.Second)
	for exited.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if exited.Load() != update.ExitRestart {
		t.Fatalf("exit %d states %v", exited.Load(), states)
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "old-binary" {
		t.Fatalf("prev %q %v", prev, err)
	}
	update.SetSerial("9")
	n.upd.settle()
	st, err := update.Load(n.cfg.UpdatePath())
	if err != nil || st.Pending != nil {
		t.Fatalf("pending %+v %v", st.Pending, err)
	}
	prev, err = os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "old-binary" {
		t.Fatalf("prev removed %+v %v", prev, err)
	}
}

func TestApplyRefusedWhileChecking(t *testing.T) {
	n, _ := newTestNode(t)
	n.upd.mu.Lock()
	n.upd.state = "checking"
	n.upd.available = true
	n.upd.base = "http://127.0.0.1:9/"
	n.upd.file = update.File{Name: "tether-linux-amd64"}
	n.upd.mu.Unlock()
	ok, why := n.upd.beginApply()
	if ok || why != "" {
		t.Fatalf("apply during check: %v %q", ok, why)
	}
}

type gateSender struct {
	in  chan struct{}
	rel chan struct{}
}

func (g gateSender) Connected() bool { return true }

func (g gateSender) Send(context.Context, string, string, string, string) error {
	g.in <- struct{}{}
	<-g.rel
	return nil
}

func TestUpdateBusyCoversInFlightWork(t *testing.T) {
	n, _ := newTestNode(t)
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("idle node reported busy")
	}

	var once sync.Once
	rel := make(chan struct{})
	wake := func() { once.Do(func() { close(rel) }) }
	defer wake()
	in := make(chan struct{})
	n.SetSender(gateSender{in: in, rel: rel})
	if _, _, err := n.Queue.Enqueue("c1", "hello", "local", time.Now()); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		n.tryDispatch("c1", "idle")
		close(done)
	}()
	select {
	case <-in:
	case <-time.After(2 * time.Second):
		t.Fatal("cursor dispatch did not reach Send")
	}
	if n.Generating("c1") {
		t.Fatal("generating already set")
	}
	if hard, _ := n.updateBusy(); !hard {
		t.Fatal("a popped cursor send should hold the update")
	}
	wake()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("cursor dispatch did not return")
	}
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("cursor dispatch still busy")
	}

	rel2 := make(chan struct{})
	var once2 sync.Once
	wake2 := func() { once2.Do(func() { close(rel2) }) }
	defer wake2()
	in2 := make(chan struct{})
	orig := queueHosts[hostDSH]
	t.Cleanup(func() { queueHosts[hostDSH] = orig })
	queueHosts[hostDSH] = &queueHost{
		name: hostDSH, via: "dsh-bridge", stopped: orig.stopped,
		read: func(*Node, context.Context, string) hostReading { return readingIdle },
		deliver: func(*Node, context.Context, string, queue.Item) error {
			in2 <- struct{}{}
			<-rel2
			return errHostBusy
		},
	}
	if _, _, err := n.Queue.EnqueueFor(hostDSH, "d1", "hello", "local", "", "", time.Now()); err != nil {
		t.Fatal(err)
	}
	done2 := make(chan struct{})
	go func() {
		n.hostTry("d1", "send", time.Time{})
		close(done2)
	}()
	select {
	case <-in2:
	case <-time.After(2 * time.Second):
		t.Fatal("host delivery did not start")
	}
	if n.hq.inFlight() {
		t.Fatal("awaiting or trying was set before delivery returned")
	}
	if hard, _ := n.updateBusy(); !hard {
		t.Fatal("a popped host delivery should hold the update")
	}
	wake2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("host delivery did not return")
	}
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("host delivery still busy")
	}

	if !n.kiro.claim("s1") {
		t.Fatal("claim")
	}
	if hard, _ := n.updateBusy(); !hard {
		n.kiro.release("s1")
		t.Fatal("a kiro send should hold the update")
	}
	n.kiro.release("s1")
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("released kiro send still busy")
	}

	n.beginBusy()
	if hard, _ := n.updateBusy(); !hard {
		n.endBusy()
		t.Fatal("an approval replay should hold the update")
	}
	n.endBusy()
	if !holdAccount() {
		t.Fatal("account lock")
	}
	if hard, _ := n.updateBusy(); !hard {
		releaseAccount()
		t.Fatal("an account switch should hold the update")
	}
	releaseAccount()
	n.patching.Add(1)
	if hard, _ := n.updateBusy(); !hard {
		n.patching.Add(-1)
		t.Fatal("a cursor patch apply should hold the update")
	}
	n.patching.Add(-1)
	if n.plugins != nil {
		n.plugins.EnterPatch()
		if hard, _ := n.updateBusy(); !hard {
			n.plugins.LeavePatch()
			t.Fatal("a plugin patch rebuild should hold the update")
		}
		n.plugins.LeavePatch()
	}
	if hard, soft := n.updateBusy(); hard || soft {
		t.Fatal("idle node reported busy after extra holds")
	}
}

func TestNodeUpdateActions(t *testing.T) {
	base, hits := serveSigned(t, []byte("body"), 4)
	n, _, srv := startRemote(t)
	n.upd.bases = []string{base}
	n.upd.poll = 20 * time.Millisecond
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	sub := n.Hub.Subscribe(16)

	res := cl.do(signed(n, id, "node.update.check", `{"refresh":true}`))
	if !res.OK || (!strings.Contains(string(res.Result), `"state":"checking"`) && !strings.Contains(string(res.Result), `"state":"idle"`)) {
		t.Fatalf("check %+v", res)
	}
	v := waitUpdate(t, n, "idle")
	if !v.Available || hits.Load() != 1 {
		t.Fatalf("after check %+v hits %d", v, hits.Load())
	}
	res = cl.do(signed(n, id, "node.update.check", `{"refresh":true}`))
	if !res.OK {
		t.Fatalf("second check %+v", res)
	}
	time.Sleep(50 * time.Millisecond)
	if hits.Load() != 1 {
		t.Fatalf("refresh was not limited: %d", hits.Load())
	}
	seeUpdate(t, sub)
	for _, e := range n.Events.Recent("", 40) {
		if e.Type == protocol.EventUpdateChanged {
			t.Fatal("update.changed was stored")
		}
	}
	st, err := n.Do(context.Background(), Caller{}, "cursor.status", json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if st.(CursorStatus).Update.State == "" {
		t.Fatal("cursor.status has no update")
	}
	refused(t, cl.do(signed(n, id, "node.update.apply", `{}`)))
	refused(t, cl.do(signed(n, id, "node.update.auto", `{"on":true}`)))
	for _, action := range []string{"node.update.check", "node.update.apply", "node.update.auto", "device.list", "device.unpair", "device.revoke"} {
		_, err := n.Do(context.Background(), Caller{Share: "s"}, action, json.RawMessage(`{}`))
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.CodeUnauthorized {
			t.Fatalf("guest %s: %v", action, err)
		}
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.NodeUpdateApply, capability.NodeUpdateAuto}, nil); err != nil {
		t.Fatal(err)
	}
	n.exit = func(int) {}
	exe := filepath.Join(t.TempDir(), "tether")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	n.upd.exe = exe
	n.upd.run = func(context.Context, string, []string, []string) ([]byte, error) {
		return []byte(`{"version":"0.9.0","serial":4}`), nil
	}
	res = cl.do(signed(n, id, "node.update.auto", `{"on":true}`))
	if !res.OK || !strings.Contains(string(res.Result), `"auto":true`) {
		t.Fatalf("auto %+v", res)
	}
	waitUpdate(t, n, "restarting")
}

func TestNodeUpdateHardBusyBlocksAfterDeadline(t *testing.T) {
	rel := startSignedRel(t)
	rel.put(t, []byte("new-binary"), 9)
	n, _ := newTestNode(t)
	var exited atomic.Int32
	n.exit = func(code int) { exited.Store(int32(code)) }
	exe := writeExe(t)
	n.upd.bases = []string{rel.url}
	n.upd.exe = exe
	n.upd.poll = 20 * time.Millisecond
	n.upd.refreshEvery = 0
	n.upd.run = probeByBody(map[string]int64{"new-binary": 9})
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	waitUpdate(t, n, "idle")
	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	n.beginCreate()
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	if _, err := n.Do(context.Background(), Caller{}, "node.update.apply", json.RawMessage(`{"wait":"80ms"}`)); err != nil {
		t.Fatal(err)
	}
	states := collectUpdateStates(t, sub, "staged", 5*time.Second)
	if !hasState(states, "waiting-idle") {
		t.Fatalf("states %v", states)
	}
	time.Sleep(150 * time.Millisecond)
	if exited.Load() != 0 {
		t.Fatalf("restarted while hard-busy: %d", exited.Load())
	}
	v := waitUpdate(t, n, "staged")
	if v.State != "staged" {
		t.Fatalf("view %+v", v)
	}
	n.endCreate()
	deadline := time.Now().Add(5 * time.Second)
	for exited.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}
	if exited.Load() != update.ExitRestart {
		t.Fatalf("exit %d after hard-busy cleared", exited.Load())
	}
}

func TestNodeUpdateCheckRefreshWhileStaged(t *testing.T) {
	rel := startSignedRel(t)
	rel.put(t, []byte("bin-9"), 9)
	n, _ := newTestNode(t)
	n.exit = func(int) {}
	exe := writeExe(t)
	n.upd.bases = []string{rel.url}
	n.upd.exe = exe
	n.upd.poll = 20 * time.Millisecond
	n.upd.refreshEvery = 0
	n.upd.run = probeByBody(map[string]int64{"bin-9": 9, "bin-10": 10})
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	waitUpdate(t, n, "idle")
	n.beginCreate()
	if _, err := n.Do(context.Background(), Caller{}, "node.update.apply", json.RawMessage(`{"wait":"0s"}`)); err != nil {
		t.Fatal(err)
	}
	waitUpdate(t, n, "staged")
	hits := rel.hits.Load()
	rel.put(t, []byte("bin-10"), 10)
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	var v updateView
	for time.Now().Before(deadline) {
		raw, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		v = viewOf(t, raw)
		if v.State == "staged" && v.LatestSerial == 10 && v.Available && rel.hits.Load() > hits {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("refresh while staged %+v hits %d->%d", v, hits, rel.hits.Load())
}

func TestNodeUpdateApplyNewerWhileStagedKeepsPrev(t *testing.T) {
	rel := startSignedRel(t)
	rel.put(t, []byte("bin-9"), 9)
	n, _ := newTestNode(t)
	var exited atomic.Int32
	n.exit = func(code int) { exited.Store(int32(code)) }
	exe := writeExe(t)
	n.upd.bases = []string{rel.url}
	n.upd.exe = exe
	n.upd.poll = 20 * time.Millisecond
	n.upd.refreshEvery = 0
	n.upd.run = probeByBody(map[string]int64{"bin-9": 9, "bin-10": 10})
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	waitUpdate(t, n, "idle")
	n.beginCreate()
	if _, err := n.Do(context.Background(), Caller{}, "node.update.apply", json.RawMessage(`{"wait":"0s"}`)); err != nil {
		t.Fatal(err)
	}
	waitUpdate(t, n, "staged")
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != "bin-9" {
		t.Fatalf("staged exe %q %v", got, err)
	}
	rel.put(t, []byte("bin-10"), 10)
	if _, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{"refresh":true}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := n.Do(context.Background(), Caller{}, "node.update.check", json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		if viewOf(t, raw).LatestSerial == 10 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	sub := n.Hub.Subscribe(32)
	defer sub.Close()
	if _, err := n.Do(context.Background(), Caller{}, "node.update.apply", json.RawMessage(`{"wait":"0s"}`)); err != nil {
		t.Fatal(err)
	}
	states := collectUpdateStates(t, sub, "staged", 5*time.Second)
	if hasState(states, "waiting-idle") {
		t.Fatalf("overlay from staged returned to waiting-idle: %v", states)
	}
	got, err = os.ReadFile(exe)
	if err != nil || string(got) != "bin-10" {
		t.Fatalf("newer staged exe %q %v", got, err)
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "old-binary" {
		t.Fatalf("prev %q %v", prev, err)
	}
	if exited.Load() != 0 {
		t.Fatalf("restarted while hard-busy: %d", exited.Load())
	}
	n.endCreate()
	until := time.Now().Add(5 * time.Second)
	for exited.Load() == 0 && time.Now().Before(until) {
		time.Sleep(15 * time.Millisecond)
	}
	if exited.Load() != update.ExitRestart {
		t.Fatalf("exit %d", exited.Load())
	}
	prev, err = os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "old-binary" {
		t.Fatalf("prev after restart %q %v", prev, err)
	}
}

func TestBeginApplyRefusesOverlayWithoutPending(t *testing.T) {
	n, _ := newTestNode(t)
	n.upd.mu.Lock()
	n.upd.state = "staged"
	n.upd.available = true
	n.upd.base = "http://127.0.0.1:9/"
	n.upd.file = update.File{Name: "tether-linux-amd64"}
	n.upd.latestSerial = 10
	n.upd.pending = nil
	n.upd.mu.Unlock()
	ok, why := n.upd.beginApply()
	if ok || why != "" {
		t.Fatalf("overlay without pending: %v %q", ok, why)
	}
}

func TestPWAUpdateStateStaged(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "web", "app", "devices.js"))
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if !strings.Contains(src, `"staged"`) || !strings.Contains(src, "已就位，等 tether 手上没有在途的投递就重启") {
		t.Fatal("devices.js must render staged")
	}
}

func seeUpdate(t *testing.T, s *Sub) {
	t.Helper()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == protocol.EventUpdateChanged {
				return
			}
		case <-deadline:
			t.Fatal("no update.changed")
		}
	}
}
