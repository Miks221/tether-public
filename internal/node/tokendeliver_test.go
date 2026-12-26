package node

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	hotAccessKey  = "cursorAuth/accessToken"
	hotRefreshKey = "cursorAuth/refreshToken"
	hotEmailKey   = "cursorAuth/cachedEmail"
	hotDpopKey    = "cursorAuth/" + "dpopKey"
	hotDpopJkt    = "cursorAuth/" + "dpopJkt"
)

type deliverIn struct {
	Access   string
	Refresh  string
	SignUp   string
	Email    string
	HasEmail bool
}

type deliverPeer struct {
	mu     sync.Mutex
	ops    []string
	frames []deliverIn
	write  func(deliverIn)
	reply  map[string]any
	die    bool
	dieAt  int
	failAt int
	muteAt int
}

func (p *deliverPeer) seen(op string) bool {
	return p.count(op) > 0
}

func (p *deliverPeer) count(op string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, o := range p.ops {
		if o == op {
			n++
		}
	}
	return n
}

func (p *deliverPeer) copy() []deliverIn {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]deliverIn, len(p.frames))
	copy(out, p.frames)
	return out
}

func (p *deliverPeer) serve(ws *websocket.Conn) {
	ctx := context.Background()
	for {
		var msg struct {
			ID      int    `json:"id"`
			Op      string `json:"op"`
			Payload struct {
				Access     string  `json:"access"`
				Refresh    string  `json:"refresh"`
				Email      *string `json:"email"`
				SignUpType string  `json:"signUpType"`
			} `json:"payload"`
		}
		if err := wsjson.Read(ctx, ws, &msg); err != nil {
			return
		}
		in := deliverIn{Access: msg.Payload.Access, Refresh: msg.Payload.Refresh, SignUp: msg.Payload.SignUpType}
		if msg.Payload.Email != nil {
			in.HasEmail = true
			in.Email = *msg.Payload.Email
		}
		p.mu.Lock()
		p.ops = append(p.ops, msg.Op)
		p.frames = append(p.frames, in)
		n := len(p.frames)
		write, reply, die, dieAt, failAt, muteAt := p.write, p.reply, p.die, p.dieAt, p.failAt, p.muteAt
		p.mu.Unlock()
		if write != nil {
			write(in)
		}
		if muteAt > 0 && n >= muteAt {
			continue
		}
		if die || (dieAt > 0 && n >= dieAt) {
			_ = ws.Close(websocket.StatusNormalClosure, "")
			return
		}
		body := map[string]any{"ok": true}
		if failAt > 0 && n >= failAt {
			body["ok"] = false
			body["error"] = "refused: store"
		}
		for k, v := range reply {
			body[k] = v
		}
		body["id"] = msg.ID
		body["op"] = msg.Op
		if err := wsjson.Write(ctx, ws, body); err != nil {
			return
		}
	}
}

func enableDeliver(t *testing.T, n *Node) {
	t.Helper()
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{
		Features:  []string{"token-deliver"},
		Extension: true,
		Status:    map[string]string{"token-deliver": adapters.FeatureApplied},
	}); err != nil {
		t.Fatal(err)
	}
}

func armWorkbench(t *testing.T, n *Node) {
	t.Helper()
	if n.br == nil {
		n.br = newBridges(n)
	}
	n.br.mu.Lock()
	n.br.conns[1] = &bridgeConn{}
	n.br.mu.Unlock()
}

func hotPool(t *testing.T, n *Node, sub, email string) (id, access, refresh string) {
	t.Helper()
	initPool(t, n)
	access, refresh = sessionJWT(sub), sessionJWT(sub)+"r"
	srv := cursorLoginServer(t, access, refresh, email, nil)
	s := accounts.New(n.cfg)
	s.Web = fastCursorWeb(srv)
	added, err := s.AddCursor(context.Background(), cursoracct.Session{AccessToken: access, RefreshToken: refresh, Email: email}, "test", "")
	if err != nil || len(added.Entries) != 1 || added.Entries[0].Email != email {
		t.Fatalf("pool: %+v %v", added, err)
	}
	return added.Entries[0].ID, access, refresh
}

func putAuth(t *testing.T, path string, rows map[string]string, drop []string) {
	t.Helper()
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.Exec(`CREATE TABLE IF NOT EXISTS ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`); err != nil {
		t.Fatal(err)
	}
	tx, err := h.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range rows {
		if _, err := tx.Exec(`INSERT OR REPLACE INTO ItemTable(key, value) VALUES (?, ?)`, k, v); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	for _, k := range drop {
		if _, err := tx.Exec(`DELETE FROM ItemTable WHERE key = ?`, k); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := h.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
}

func itemPresent(t *testing.T, path, key string) (string, bool) {
	t.Helper()
	h, err := sql.Open("sqlite", db.WriteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	var v string
	err = h.QueryRow(`SELECT CAST(value AS TEXT) FROM ItemTable WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return v, true
}

type hotEnv struct {
	n       *Node
	logs    *syncBuffer
	peer    *deliverPeer
	launch  *scriptLauncher
	id      string
	access  string
	refresh string
	oldA    string
	oldR    string
}

func startHot(t *testing.T, role string) *hotEnv {
	t.Helper()
	n, logs := moltenNode(t)
	n.hotEmailLimit = 400 * time.Millisecond
	l := pinRunning(t, n, "3.32.25", true)
	t.Cleanup(func() {
		if l.restarts() != 0 || len(l.urls()) != 0 {
			t.Errorf("deeplink or restart: %d %v", l.restarts(), l.urls())
		}
	})
	e := &hotEnv{n: n, logs: logs, launch: l, oldA: sessionJWT("auth0|user_old"), oldR: sessionJWT("auth0|user_old") + "old"}
	writeRows(t, n.cfg.Cursor.StateDB, map[string]string{
		hotAccessKey: e.oldA, hotRefreshKey: e.oldR, hotEmailKey: "old@example.com",
		hotDpopKey: "key-old", hotDpopJkt: "jkt-old",
	})
	e.id, e.access, e.refresh = hotPool(t, n, "auth0|user_new", "new@example.com")
	enableDeliver(t, n)
	key := bytes.Repeat([]byte{0x42}, 32)
	writeMoltenKey(t, n, key)
	if role == "workbench" {
		armWorkbench(t, n)
	} else {
		n.setMoltenSurface(molten.SurfaceMolten)
	}
	ws := dialMolten(t, n, role, key)
	e.peer = &deliverPeer{}
	go e.peer.serve(ws)
	return e
}

func (e *hotEnv) switchTo(t *testing.T) (accounts.Switched, error) {
	t.Helper()
	got, err := call(t, e.n, "account.switch", `{"key":"`+e.id+`"}`)
	if err != nil {
		return accounts.Switched{}, err
	}
	sw, ok := got.(accounts.Switched)
	if !ok {
		t.Fatalf("result %T", got)
	}
	return sw, nil
}

func (e *hotEnv) writeReal(t *testing.T, in deliverIn, extra map[string]string, drop []string) {
	t.Helper()
	rows := map[string]string{hotAccessKey: in.Access, hotRefreshKey: in.Refresh}
	if in.HasEmail {
		rows[hotEmailKey] = in.Email
	}
	for k, v := range extra {
		rows[k] = v
	}
	putAuth(t, e.n.cfg.Cursor.StateDB, rows, drop)
}

func (e *hotEnv) assertOldTokens(t *testing.T) {
	t.Helper()
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotAccessKey); !ok || got != e.oldA {
		t.Fatalf("access %q present %v", got, ok)
	}
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotRefreshKey); !ok || got != e.oldR {
		t.Fatalf("refresh %q present %v", got, ok)
	}
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopKey); !ok || got != "key-old" {
		t.Fatalf("dpopKey %q present %v", got, ok)
	}
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopJkt); !ok || got != "jkt-old" {
		t.Fatalf("dpopJkt %q present %v", got, ok)
	}
}

func TestSwitchHotDelivered(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.write = func(in deliverIn) {
		e.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
	}
	sw, err := e.switchTo(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(sw.Targets) != 1 || sw.Targets[0].Method != "hot" || sw.Targets[0].Action != "written" {
		t.Fatalf("%+v", sw.Targets)
	}
	frames := e.peer.copy()
	if len(frames) != 1 || frames[0].Access != e.access || frames[0].Refresh != e.refresh || !frames[0].HasEmail || frames[0].Email != "new@example.com" || frames[0].SignUp != "unknown" {
		t.Fatalf("frame %+v", frames)
	}
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotAccessKey); got != e.access {
		t.Fatalf("access %q", got)
	}
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "new@example.com" {
		t.Fatalf("email %q", got)
	}
	if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopJkt); ok {
		t.Fatal("jkt remains")
	}
	if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopKey); ok {
		t.Fatal("key remains")
	}
}

func TestSwitchHotRequiresSwitchGrant(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.write = func(deliverIn) { t.Error("wrote") }
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.n.rem.roster.Add("phone", id.Public(), capability.DefaultSet(), time.Now()); err != nil {
		t.Fatal(err)
	}
	_, err = e.n.accountSwitch(context.Background(), Caller{Remote: true, Device: id.ID()}, []byte(`{"key":"`+e.id+`"}`))
	if code(err) != protocol.CodeUnauthorized {
		t.Fatalf("%v", err)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("delivered without account.switch")
	}
	e.assertOldTokens(t)
}

func TestSwitchHotBusy(t *testing.T) {
	e := startHot(t, "workbench")
	e.n.mu.Lock()
	e.n.generating["c"] = true
	e.n.mu.Unlock()
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: busy") {
		t.Fatalf("%v", err)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("delivered while generating")
	}
	e.assertOldTokens(t)
}

func TestSwitchHotMismatchRestores(t *testing.T) {
	e := startHot(t, "workbench")
	var n int
	e.peer.write = func(in deliverIn) {
		n++
		if n == 1 {
			putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
				hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "other@example.com",
			}, []string{hotDpopKey, hotDpopJkt})
			return
		}
		e.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
	}
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: mismatch") || strings.Contains(err.Error(), "unsettled") {
		t.Fatalf("%v", err)
	}
	frames := e.peer.copy()
	if len(frames) != 2 || frames[1].Refresh != e.oldR || frames[1].Access != e.oldA || !frames[1].HasEmail || frames[1].Email != "old@example.com" {
		t.Fatalf("deliver-back %+v", frames)
	}
	e.assertOldTokens(t)
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "old@example.com" {
		t.Fatalf("email %q", got)
	}

	t.Run("closed", func(t *testing.T) {
		e.peer.mu.Lock()
		e.peer.die = true
		e.peer.write = func(in deliverIn) {
			putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
				hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "new@example.com",
			}, []string{hotDpopKey, hotDpopJkt})
		}
		e.peer.mu.Unlock()
		before := e.peer.count("session.deliver")
		_, err := e.switchTo(t)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsettled:") || strings.Contains(err.Error(), "failed: deliver") {
			t.Fatalf("%v", err)
		}
		if e.peer.count("session.deliver") != before+1 {
			t.Fatal("closed attempt delivered back")
		}
		if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotAccessKey); !ok || got != e.access {
			t.Fatalf("access restored after a dropped reply: %q", got)
		}
		if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotRefreshKey); !ok || got != e.refresh {
			t.Fatalf("refresh restored after a dropped reply: %q", got)
		}
		if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "new@example.com" {
			t.Fatalf("email %q", got)
		}
	})
}

func TestSwitchHotNoReplyUnsettled(t *testing.T) {
	e := startHot(t, "workbench")
	e.n.moltenPollWait = 300 * time.Millisecond
	e.peer.muteAt = 1
	e.peer.write = func(in deliverIn) {
		putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
			hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "new@example.com",
		}, []string{hotDpopKey, hotDpopJkt})
	}
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsettled:") {
		t.Fatalf("%v", err)
	}
	if e.peer.count("session.deliver") != 1 {
		t.Fatalf("delivers %d", e.peer.count("session.deliver"))
	}
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotAccessKey); !ok || got != e.access {
		t.Fatalf("access %q", got)
	}
	if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotRefreshKey); !ok || got != e.refresh {
		t.Fatalf("refresh %q", got)
	}
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "new@example.com" {
		t.Fatalf("email %q", got)
	}
	if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopKey); ok {
		t.Fatal("sqlite put the device key back")
	}
}

func TestSwitchHotRefusalRestores(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.failAt = 1
	e.peer.write = func(in deliverIn) {
		putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
			hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "new@example.com",
		}, []string{hotDpopKey, hotDpopJkt})
	}
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: deliver") || strings.Contains(err.Error(), "unsettled") {
		t.Fatalf("%v", err)
	}
	if e.peer.count("session.deliver") != 1 {
		t.Fatalf("delivers %d", e.peer.count("session.deliver"))
	}
	e.assertOldTokens(t)
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "new@example.com" {
		t.Fatalf("email %q", got)
	}
}

func TestSwitchHotDropsDpopRows(t *testing.T) {
	t.Run("workbench", func(t *testing.T) {
		e := startHot(t, "workbench")
		e.peer.write = func(in deliverIn) {
			e.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
		}
		if _, err := e.switchTo(t); err != nil {
			t.Fatal(err)
		}
		if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopJkt); ok {
			t.Fatal("jkt")
		}
		if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopKey); ok {
			t.Fatal("key")
		}
	})
	t.Run("host-residue", func(t *testing.T) {
		e := startHot(t, "host")
		e.peer.write = func(in deliverIn) {
			e.writeReal(t, in, map[string]string{hotDpopKey: "key-residue-value"}, []string{hotDpopJkt})
		}
		if _, err := e.switchTo(t); err != nil {
			t.Fatal(err)
		}
		if _, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopJkt); ok {
			t.Fatal("jkt remains")
		}
		if got, ok := itemPresent(t, e.n.cfg.Cursor.StateDB, hotDpopKey); !ok || got != "key-residue-value" {
			t.Fatalf("key %q %v", got, ok)
		}
		text := e.logs.String()
		if !strings.Contains(text, "dpop_key=residue") || strings.Contains(text, "key-residue-value") || strings.Contains(text, e.access) {
			t.Fatalf("log %s", text)
		}
	})
	t.Run("host-jkt-remains", func(t *testing.T) {
		e := startHot(t, "host")
		e.peer.write = func(in deliverIn) {
			e.writeReal(t, in, map[string]string{hotDpopJkt: "jkt-still"}, nil)
		}
		_, err := e.switchTo(t)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: check") {
			t.Fatalf("%v", err)
		}
		e.assertOldTokens(t)
	})
}

func TestDeliverRejectsSessionRT(t *testing.T) {
	e := startHot(t, "workbench")
	d := e.n.accounts().Desktop
	err := e.n.hotDeliver(context.Background(), d, cursoracct.Session{
		AccessToken:  sessionJWT("auth0|user_new"),
		RefreshToken: "session_" + "rt_" + strings.Repeat("a", 24),
	})
	if !errors.Is(err, cursoracct.ErrDeviceBound) {
		t.Fatalf("%v", err)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("device-bound refresh was sent")
	}
	e.assertOldTokens(t)

	t.Run("frame", func(t *testing.T) {
		big := paddedSession("auth0|user_new", 40000)
		err := e.n.hotDeliver(context.Background(), d, cursoracct.Session{AccessToken: big, RefreshToken: big})
		if !errors.Is(err, cursoracct.ErrHotFrame) {
			t.Fatalf("%v", err)
		}
		if e.peer.seen("session.deliver") {
			t.Fatal("oversized frame was sent")
		}
		e.assertOldTokens(t)
	})
}

func paddedSession(sub string, n int) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := `{"type":"session","sub":"` + sub + `","exp":4102444800,"pad":"` + strings.Repeat("a", n) + `"}`
	mid := base64.RawURLEncoding.EncodeToString([]byte(body))
	return head + "." + mid + ".sig"
}

func TestTokenDeliverMemoryOnly(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.write = func(in deliverIn) {
		e.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
	}
	sw, err := e.switchTo(t)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(sw)
	st, err := json.Marshal(statusOf(t, e.n))
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(e.n.cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	blob := string(raw) + string(st) + string(patch) + e.logs.String()
	if strings.Contains(blob, e.access) || strings.Contains(blob, e.refresh) {
		t.Fatal("token reached status, the patch file, the result or the log")
	}
	if !e.peer.seen("session.deliver") {
		t.Fatal("frame was not sent")
	}
}

func TestSwitchHotTokensOnly(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.write = func(in deliverIn) {
		putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
			hotAccessKey: in.Access, hotRefreshKey: in.Refresh,
		}, []string{hotDpopKey, hotDpopJkt})
	}
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: mismatch") || strings.Contains(err.Error(), "unsettled") {
		t.Fatalf("%v", err)
	}
	frames := e.peer.copy()
	if len(frames) != 2 || !frames[0].HasEmail || frames[1].Refresh != e.oldR || !frames[1].HasEmail || frames[1].Email != "old@example.com" {
		t.Fatalf("frames %+v", frames)
	}
	e.assertOldTokens(t)
	if got, _ := itemPresent(t, e.n.cfg.Cursor.StateDB, hotEmailKey); got != "old@example.com" {
		t.Fatalf("email %q", got)
	}
}

func TestSwitchHotUnsettled(t *testing.T) {
	t.Run("deliver-back", func(t *testing.T) {
		e := startHot(t, "workbench")
		e.peer.dieAt = 2
		e.peer.write = func(in deliverIn) {
			putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
				hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "other@example.com",
			}, []string{hotDpopKey, hotDpopJkt})
		}
		_, err := e.switchTo(t)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsettled:") || strings.Contains(err.Error(), "failed: mismatch") {
			t.Fatalf("%v", err)
		}
		frames := e.peer.copy()
		if len(frames) != 2 || frames[1].Refresh != e.oldR || !frames[1].HasEmail || frames[1].Email != "old@example.com" {
			t.Fatalf("frames %+v", frames)
		}
		e.assertOldTokens(t)
	})
	t.Run("writeback", func(t *testing.T) {
		e := startHot(t, "workbench")
		var n int
		e.peer.write = func(in deliverIn) {
			n++
			if n == 1 {
				putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
					hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "other@example.com",
				}, []string{hotDpopKey, hotDpopJkt})
				return
			}
			if err := os.Remove(e.n.cfg.Cursor.StateDB); err != nil {
				t.Errorf("remove %v", err)
			}
		}
		_, err := e.switchTo(t)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "unsettled:") {
			t.Fatalf("%v", err)
		}
		if e.peer.count("session.deliver") != 2 {
			t.Fatalf("delivers %d", e.peer.count("session.deliver"))
		}
	})
}

func TestSwitchHotSkipsBoundRollback(t *testing.T) {
	e := startHot(t, "workbench")
	bound := "session_" + "rt_" + strings.Repeat("b", 24)
	putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
		hotAccessKey: e.oldA, hotRefreshKey: bound, hotEmailKey: "old@example.com",
		hotDpopKey: "key-old", hotDpopJkt: "jkt-old",
	}, nil)
	e.oldR = bound
	e.peer.write = func(in deliverIn) {
		putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
			hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "other@example.com",
		}, []string{hotDpopKey, hotDpopJkt})
	}
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: mismatch") || strings.Contains(err.Error(), "unsettled") {
		t.Fatalf("%v", err)
	}
	if e.peer.count("session.deliver") != 1 {
		t.Fatalf("delivered back a device-bound refresh: %d", e.peer.count("session.deliver"))
	}
	e.assertOldTokens(t)

	t.Run("encrypted", func(t *testing.T) {
		e := startHot(t, "workbench")
		a, ok := adapters.For("3.32.25")
		if !ok || a.LoginShape == nil {
			t.Fatal("shape")
		}
		sealed := a.LoginShape().EncryptedPrefix + "sealed"
		putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
			hotAccessKey: e.oldA, hotRefreshKey: sealed, hotEmailKey: "old@example.com",
			hotDpopKey: "key-old", hotDpopJkt: "jkt-old",
		}, nil)
		e.oldR = sealed
		e.peer.write = func(in deliverIn) {
			putAuth(t, e.n.cfg.Cursor.StateDB, map[string]string{
				hotAccessKey: in.Access, hotRefreshKey: in.Refresh, hotEmailKey: "other@example.com",
			}, []string{hotDpopKey, hotDpopJkt})
		}
		_, err := e.switchTo(t)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: mismatch") || strings.Contains(err.Error(), "unsettled") {
			t.Fatalf("%v", err)
		}
		if e.peer.count("session.deliver") != 1 {
			t.Fatalf("delivered back an encrypted refresh: %d", e.peer.count("session.deliver"))
		}
		e.assertOldTokens(t)
	})
}

func TestSwitchHotSendsSignUp(t *testing.T) {
	e := startHot(t, "workbench")
	e.peer.write = func(in deliverIn) {
		e.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
	}
	err := e.n.hotDeliver(context.Background(), e.n.accounts().Desktop, cursoracct.Session{
		AccessToken: e.access, RefreshToken: e.refresh, Email: "new@example.com",
		Rows: map[string]string{hotRowSignUp: "Google"},
	})
	if err != nil {
		t.Fatal(err)
	}
	frames := e.peer.copy()
	if len(frames) != 1 || frames[0].SignUp != "Google" || frames[0].Email != "new@example.com" {
		t.Fatalf("%+v", frames)
	}

	e2 := startHot(t, "workbench")
	e2.peer.write = func(in deliverIn) {
		e2.writeReal(t, in, nil, []string{hotDpopKey, hotDpopJkt})
	}
	err = e2.n.hotDeliver(context.Background(), e2.n.accounts().Desktop, cursoracct.Session{
		AccessToken: e2.access, RefreshToken: e2.refresh, Email: "new@example.com",
		Rows: map[string]string{hotRowSignUp: "NotAType"},
	})
	if err != nil {
		t.Fatal(err)
	}
	frames = e2.peer.copy()
	if len(frames) != 1 || frames[0].SignUp != "unknown" {
		t.Fatalf("%+v", frames)
	}
}

func TestSwitchHotUIGenerating(t *testing.T) {
	e := startHot(t, "workbench")
	e.n.mu.Lock()
	e.n.uiGenerating["c"] = true
	e.n.mu.Unlock()
	_, err := e.switchTo(t)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed: busy") {
		t.Fatalf("%v", err)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("delivered while the window reported generating")
	}
	e.assertOldTokens(t)
}

func TestSwitchHotBusyIgnoresAccountLock(t *testing.T) {
	n, _ := moltenNode(t)
	if !holdAccount() {
		t.Fatal("lock")
	}
	defer releaseAccount()
	if n.loginBusy() {
		t.Fatal("account lock counted as busy")
	}
}

func TestSwitchGeneratingLeavesOtherTargets(t *testing.T) {
	e := startHot(t, "workbench")
	e.n.mu.Lock()
	e.n.generating["c"] = true
	e.n.mu.Unlock()
	got, err := call(t, e.n, "account.switch", `{"key":"`+e.id+`","targets":["cli"]}`)
	if err != nil {
		t.Fatal(err)
	}
	sw, ok := got.(accounts.Switched)
	if !ok || len(sw.Targets) != 1 || sw.Targets[0].Target != accounts.TargetCLI || sw.Targets[0].Action != "written" {
		t.Fatalf("%+v", got)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("cli switch delivered to the desktop")
	}
	e.assertOldTokens(t)
	if e.n.accounts().CLI.Current(context.Background()) != "auth0|user_new" {
		t.Fatal("cli was not written")
	}

	_, err = call(t, e.n, "account.paste", `{"text":"not-a-login"}`)
	if err == nil || strings.Contains(err.Error(), "failed: busy") || e.peer.seen("session.deliver") {
		t.Fatalf("paste %v", err)
	}

	e.launch.setRunning(false)
	e.n.mu.Lock()
	e.n.generating["c"] = false
	e.n.uiGenerating["c"] = true
	e.n.mu.Unlock()
	cold, err := e.switchTo(t)
	if err != nil {
		t.Fatal(err)
	}
	if len(cold.Targets) != 1 || cold.Targets[0].Method != "cold" {
		t.Fatalf("%+v", cold.Targets)
	}
	if e.peer.seen("session.deliver") {
		t.Fatal("cold switch delivered")
	}
}
