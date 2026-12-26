package capability

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

var t0 = time.Date(2026, 10, 20, 16, 0, 0, 0, time.UTC)

type fixture struct {
	dir   string
	id    *identity.Identity
	other *identity.Identity
	node  string // id of the node the verifier guards
	v     *Verifier
	clock time.Time
}

func newFixture(t *testing.T, grants Set) *fixture {
	t.Helper()
	dir := t.TempDir()
	id, _ := identity.Generate()
	other, _ := identity.Generate()
	node, _ := identity.Generate()
	roster, err := LoadRoster(filepath.Join(dir, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roster.Add("phone", id.Public(), grants, t0); err != nil {
		t.Fatal(err)
	}
	nonces, err := NewNonceStore(filepath.Join(dir, "nonces.log"), 10*time.Minute, t0)
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{dir: dir, id: id, other: other, node: node.ID(), clock: t0}
	f.v = &Verifier{Roster: roster, Nonces: nonces, Node: f.node, Window: 2 * time.Minute, Now: func() time.Time { return f.clock }}
	return f
}

func (f *fixture) request(action Action, nonce string) protocol.Request {
	req := protocol.Request{ID: "r-" + nonce, Action: string(action), Args: json.RawMessage(`{"limit":3}`)}
	Sign(&req, f.id, f.node, f.clock, nonce)
	return req
}

func TestVerifyHappyPath(t *testing.T) {
	f := newFixture(t, DefaultSet())
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-happy-0001")); err != nil {
		t.Fatalf("valid request rejected: %s %v", reason, err)
	}
}

func TestVerifyOrderAndReasons(t *testing.T) {
	f := newFixture(t, DefaultSet())
	elsewhere, _ := identity.Generate() // another node the device is paired with
	cases := []struct {
		name   string
		build  func() protocol.Request
		reason string
	}{
		{"unknown device", func() protocol.Request {
			req := protocol.Request{ID: "x", Action: string(ConversationsList)}
			Sign(&req, f.other, f.node, f.clock, "nonce-unknown-001")
			return req
		}, "unknown-device"},
		{"signed for another node", func() protocol.Request {
			req := protocol.Request{ID: "x", Action: string(ConversationsList)}
			Sign(&req, f.id, elsewhere.ID(), f.clock, "nonce-node-000001")
			return req
		}, "bad-signature"},
		{"another node's request renamed to this one", func() protocol.Request {
			req := protocol.Request{ID: "x", Action: string(ConversationsList)}
			Sign(&req, f.id, elsewhere.ID(), f.clock, "nonce-node-000002")
			req.Node = f.node
			return req
		}, "bad-signature"},
		{"no node", func() protocol.Request {
			req := f.request(ConversationsList, "nonce-node-000003")
			req.Node = ""
			return req
		}, "malformed"},
		{"bad signature", func() protocol.Request {
			req := f.request(ConversationsList, "nonce-badsig-0001")
			req.Action = string(ConversationRead) // tamper after signing
			return req
		}, "bad-signature"},
		{"garbage signature", func() protocol.Request {
			req := f.request(ConversationsList, "nonce-badsig-0002")
			req.Sig = "***"
			return req
		}, "bad-signature"},
		{"stale past", func() protocol.Request {
			req := protocol.Request{ID: "x", Action: string(ConversationsList)}
			Sign(&req, f.id, f.node, f.clock.Add(-3*time.Minute), "nonce-stale-00001")
			return req
		}, "stale"},
		{"stale future", func() protocol.Request {
			req := protocol.Request{ID: "x", Action: string(ConversationsList)}
			Sign(&req, f.id, f.node, f.clock.Add(3*time.Minute), "nonce-stale-00002")
			return req
		}, "stale"},
		{"unknown action", func() protocol.Request { return f.request(Action("shell.exec"), "nonce-action-0001") }, "unknown-action"},
		{"not granted", func() protocol.Request { return f.request(FSFind, "nonce-grant-00001") }, "not-granted"},
		{"malformed", func() protocol.Request {
			req := f.request(ConversationsList, "nonce-malformed-1")
			req.Nonce = ""
			return req
		}, "malformed"},
		{"short nonce", func() protocol.Request { return f.request(ConversationsList, "short-nonce") }, "malformed"},
		{"nonce with a line break", func() protocol.Request { return f.request(ConversationsList, "nonce-line-0001\nx 2099") }, "malformed"},
	}
	for _, c := range cases {
		reason, err := f.v.Verify(c.build())
		if !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: want ErrUnauthorized, got %v", c.name, err)
		}
		if len(reason) < len(c.reason) || reason[:len(c.reason)] != c.reason {
			t.Fatalf("%s: reason %q, want prefix %q", c.name, reason, c.reason)
		}
	}
}

func TestReplayIsRejectedAcrossRestart(t *testing.T) {
	f := newFixture(t, DefaultSet())
	req := f.request(ConversationsList, "nonce-once-000001")
	if _, err := f.v.Verify(req); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(req); !errors.Is(err, ErrUnauthorized) || reason != "replay" {
		t.Fatalf("replay accepted: %s %v", reason, err)
	}
	// a second nonce store loading the same file still remembers it ...
	reloaded, err := NewNonceStore(filepath.Join(f.dir, "nonces.log"), 10*time.Minute, f.clock.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	f.v.Nonces = reloaded
	f.clock = f.clock.Add(time.Minute)
	if reason, err := f.v.Verify(req); !errors.Is(err, ErrUnauthorized) || reason != "replay" {
		t.Fatalf("replay accepted after reload: %s %v", reason, err)
	}
	// ... and forgets it once the ttl has passed (the request is then stale anyway).
	expired, err := NewNonceStore(filepath.Join(f.dir, "nonces.log"), 10*time.Minute, t0.Add(11*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if fresh, _ := expired.Remember(req.Device+":"+req.Nonce, t0.Add(11*time.Minute)); !fresh {
		t.Fatal("nonce must be forgotten after ttl")
	}
}

// A full disk is stood in for by a directory the store cannot write: the
// node still starts, keeps the old file, and refuses replays from memory.
func TestNonceStoreThatCannotWrite(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory the test user cannot write")
	}
	f := newFixture(t, DefaultSet())
	dir := t.TempDir()
	path := filepath.Join(dir, "nonces.log")
	old := "dev:kept " + t0.Add(5*time.Minute).UTC().Format(time.RFC3339Nano) + "\n"
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	store, err := NewNonceStore(path, 10*time.Minute, t0)
	if err != nil {
		t.Fatalf("a store that cannot compact must still open: %v", err)
	}
	if body, _ := os.ReadFile(path); string(body) != old {
		t.Fatalf("file changed under a failed compact: %q", body)
	}
	if fresh, _ := store.Remember("dev:kept", t0); fresh {
		t.Fatal("a nonce from the old file was forgotten")
	}
	if err := os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	f.v.Nonces = store
	req := f.request(ConversationsList, "nonce-nodisk-0001")
	if reason, err := f.v.Verify(req); err != nil {
		t.Fatalf("a fresh request refused because the file is not writable: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(req); !errors.Is(err, ErrUnauthorized) || reason != "replay" {
		t.Fatalf("replay accepted while the file is not writable: %s %v", reason, err)
	}
}

func TestNonceIsScopedPerDevice(t *testing.T) {
	f := newFixture(t, DefaultSet())
	if _, err := f.v.Roster.Add("laptop", f.other.Public(), DefaultSet(), t0); err != nil {
		t.Fatal(err)
	}
	a := f.request(ConversationsList, "nonce-shared-0001")
	b := protocol.Request{ID: "b", Action: string(ConversationsList)}
	Sign(&b, f.other, f.node, f.clock, "nonce-shared-0001")
	if _, err := f.v.Verify(a); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(b); err != nil {
		t.Fatalf("same nonce from another device must be independent: %s %v", reason, err)
	}
}

func TestRosterPersistenceAndRevoke(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, "devices.json")
	reloaded, err := LoadRoster(path)
	if err != nil {
		t.Fatal(err)
	}
	d := reloaded.Get(f.id.ID())
	if d == nil || d.Name != "phone" || len(d.Grants) != len(DefaultSet()) {
		t.Fatalf("roster did not persist: %+v", d)
	}
	if err := reloaded.Revoke(f.id.ID()); err != nil {
		t.Fatal(err)
	}
	again, _ := LoadRoster(path)
	if again.Get(f.id.ID()) != nil || len(again.List()) != 0 {
		t.Fatal("revoked device still present after reload")
	}
	f.v.Roster = again
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-after-revoke")); !errors.Is(err, ErrUnauthorized) || reason != "unknown-device" {
		t.Fatalf("revoked device still authorized: %s %v", reason, err)
	}
}

func TestRosterRejectsForgedEntry(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "devices.json")
	id, _ := identity.Generate()
	roster, _ := LoadRoster(path)
	if _, err := roster.Add("phone", id.Public(), DefaultSet(), t0); err != nil {
		t.Fatal(err)
	}
	// claim another device id with this key
	raw := `[{"id":"dev_FORGED","name":"x","public_key":"` + identity.EncodePublic(id.Public()) + `","grants":["conversations.list"],"paired_at":"2026-10-20T16:00:00Z"}]`
	if err := writeFile(path, raw); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadRoster(path); err == nil {
		t.Fatal("forged roster entry accepted")
	}
}

func TestDefaultSetHasReplySuggest(t *testing.T) {
	s := DefaultSet()
	if !s[ReplySuggest] {
		t.Fatal("reply.suggest must be on by default")
	}
}

func TestDesktopRestartRequiresNamedGrant(t *testing.T) {
	for _, action := range []Action{CodexRestart, KiroRestart, DSHRestart, AntigravityRestart} {
		if !Known(action) || !Grantable(action) || DefaultSet()[action] || DefaultAccount().Covers(action) {
			t.Fatalf("unexpected restart policy for %s", action)
		}
		denied := newFixture(t, Set{Any: true, CursorRestart: true})
		if reason, err := denied.v.Verify(denied.request(action, "nonce-restart-star")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
			t.Fatalf("%s with wildcard: %s %v", action, reason, err)
		}
		granted := newFixture(t, Set{action: true})
		if reason, err := granted.v.Verify(granted.request(action, "nonce-restart-named")); err != nil {
			t.Fatalf("%s named: %s %v", action, reason, err)
		}
	}
}

func TestDefaultSet(t *testing.T) {
	s := DefaultSet()
	for _, off := range []Action{FSFind, CursorPatch, CodexConversationNew, CodexInteractionRespond, KiroConversationNew, KiroInteractionRespond, KiroOpen, DSHConversationNew, DSHInteractionRespond, ModelAsk, AccountSwitch, AccountCapture, AccountToken, AccountPaste, ShareCreate, ShareList, ShareRevoke, ShareInfo, ShareRead, ShareSubscribe, ShareSend} {
		if s[off] {
			t.Fatalf("%s must be off by default", off)
		}
	}
	for _, on := range []Action{ConversationsList, ConversationSend, QueuePrioritize, QueueCancel, QueueEdit, QueueResume, ApprovalAnswer, ApprovalGet, CursorOpen, CodexOpen, ClientMetrics, AccountList, PluginList, PluginJob, DSHStatus, DSHConversationSend, DSHModels, PolicyGet, PolicySet, UsageGet} {
		if !s[on] {
			t.Fatalf("%s must be on by default", on)
		}
	}
	if Known(Action("shell.exec")) {
		t.Fatal("shell.exec must never be a known action")
	}
	f := newFixture(t, s)
	if reason, err := f.v.Verify(f.request(DSHConversationSend, "nonce-dsh-send-01")); err != nil {
		t.Fatalf("dsh send is in the default set: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(DSHConversationNew, "nonce-dsh-new-001")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("dsh new must not be granted: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(DSHInteractionRespond, "nonce-dsh-ask-001")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("dsh answer must not be granted: %s %v", reason, err)
	}
}

// queue.resume follows the other queue actions: a new device gets it, and
// "*" covers it. It is not one of the by-name actions.
func TestQueueResumeCoveredByStar(t *testing.T) {
	if !Known(QueueResume) || !Grantable(QueueResume) {
		t.Fatal("queue.resume must be known and grantable")
	}
	if slices.Contains(ByNameOnly, QueueResume) || slices.Contains(GuestOnly, QueueResume) || slices.Contains(DeviceOnly, QueueResume) {
		t.Fatal("queue.resume is covered by *, like the other queue actions")
	}
	if !DefaultSet()[QueueResume] {
		t.Fatal("queue.resume is on by default")
	}
	star := newFixture(t, Set{Any: true})
	if reason, err := star.v.Verify(star.request(QueueResume, "nonce-queue-resume-1")); err != nil {
		t.Fatalf("* covers queue.resume: %s %v", reason, err)
	}
	fresh := newFixture(t, DefaultSet())
	if reason, err := fresh.v.Verify(fresh.request(QueueResume, "nonce-queue-resume-2")); err != nil {
		t.Fatalf("a new device: %s %v", reason, err)
	}
}

// Codex's approval answer follows Kiro's: a new device does not get it, and
// "*" covers it. It is not one of the by-name Cursor actions.
func TestCodexAnswerFollowsKiro(t *testing.T) {
	if !Known(CodexInteractionRespond) || !Grantable(CodexInteractionRespond) {
		t.Fatal("codex.interaction.respond must be known and grantable")
	}
	if slices.Contains(ByNameOnly, CodexInteractionRespond) || slices.Contains(ByNameOnly, KiroInteractionRespond) {
		t.Fatal("codex.interaction.respond is covered by *, as kiro.interaction.respond is")
	}
	if DefaultSet()[CodexInteractionRespond] || DefaultSet()[KiroInteractionRespond] {
		t.Fatal("both approval answers are off by default")
	}
	star := newFixture(t, Set{Any: true})
	if reason, err := star.v.Verify(star.request(CodexInteractionRespond, "nonce-codex-ask-01")); err != nil {
		t.Fatalf("* covers codex.interaction.respond: %s %v", reason, err)
	}
	fresh := newFixture(t, DefaultSet())
	if reason, err := fresh.v.Verify(fresh.request(CodexInteractionRespond, "nonce-codex-ask-02")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("a new device: %s %v", reason, err)
	}
	if _, err := fresh.v.Roster.SetGrants(fresh.id.ID(), []Action{CodexInteractionRespond}, nil); err != nil {
		t.Fatal(err)
	}
	if reason, err := fresh.v.Verify(fresh.request(CodexInteractionRespond, "nonce-codex-ask-03")); err != nil {
		t.Fatalf("granted by name: %s %v", reason, err)
	}
}

func TestDefaultSetUpdate(t *testing.T) {
	s := DefaultSet()
	for _, on := range []Action{NodeUpdateCheck, DeviceList, DeviceUnpair, DeviceRename} {
		if !s[on] {
			t.Fatalf("%s must be on by default", on)
		}
	}
	for _, off := range []Action{NodeUpdateApply, NodeUpdateAuto, DeviceRevoke} {
		if s[off] {
			t.Fatalf("%s must be off by default", off)
		}
	}
	if !Known(NodeUpdateApply) || !Grantable(DeviceRevoke) {
		t.Fatal("update and device actions must be known and grantable")
	}
	f := newFixture(t, s)
	if reason, err := f.v.Verify(f.request(NodeUpdateCheck, "nonce-upd-check-01")); err != nil {
		t.Fatalf("update check is in the default set: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(DeviceUnpair, "nonce-dev-unpair-1")); err != nil {
		t.Fatalf("unpair is in the default set: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(DeviceRename, "nonce-dev-rename-1")); err != nil {
		t.Fatalf("rename is in the default set: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(NodeUpdateApply, "nonce-upd-apply-01")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("update apply must not be granted: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(DeviceRevoke, "nonce-dev-revoke-1")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("device revoke must not be granted: %s %v", reason, err)
	}
}

// Uploading pictures is in the default set, a grant like any other (Any
// covers it), and never a guest's.
func TestDefaultSetAttach(t *testing.T) {
	s := DefaultSet()
	if !s[ConversationAttach] || !Known(ConversationAttach) || !Grantable(ConversationAttach) {
		t.Fatalf("conversation.attach: default %v known %v grantable %v", s[ConversationAttach], Known(ConversationAttach), Grantable(ConversationAttach))
	}
	if slices.Contains(GuestOnly, ConversationAttach) {
		t.Fatal("conversation.attach must not be a guest action")
	}
	f := newFixture(t, s)
	if reason, err := f.v.Verify(f.request(ConversationAttach, "nonce-attach-001")); err != nil {
		t.Fatalf("attach is in the default set: %s %v", reason, err)
	}
	g := newFixture(t, Set{ConversationRead: true})
	if reason, err := g.v.Verify(g.request(ConversationAttach, "nonce-attach-002")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("a device paired without it must not upload: %s %v", reason, err)
	}
	d, err := g.v.Roster.SetGrants(g.id.ID(), []Action{Any}, nil)
	if err != nil || !d.Has(ConversationAttach) {
		t.Fatalf("Any must cover conversation.attach: %v", err)
	}
	if reason, err := g.v.Verify(g.request(ConversationAttach, "nonce-attach-003")); err != nil {
		t.Fatalf("attach under *: %s %v", reason, err)
	}
}

func TestDefaultSetAntigravity(t *testing.T) {
	s := DefaultSet()
	for _, on := range []Action{AntigravityStatus, AntigravityConversationsList, AntigravityConversationRead, AntigravityConversationSend, AntigravityInterrupt, AntigravityModels} {
		if !s[on] {
			t.Fatalf("%s must be on by default", on)
		}
	}
	for _, off := range []Action{AntigravityConversationNew, AntigravityInteractionRespond} {
		if s[off] {
			t.Fatalf("%s must be off by default", off)
		}
	}
	f := newFixture(t, s)
	if reason, err := f.v.Verify(f.request(AntigravityConversationSend, "nonce-ag-send-01")); err != nil {
		t.Fatalf("antigravity send is in the default set: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(AntigravityConversationNew, "nonce-ag-new-001")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("antigravity new must not be granted: %s %v", reason, err)
	}
	if reason, err := f.v.Verify(f.request(AntigravityInteractionRespond, "nonce-ag-ask-001")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("antigravity answer must not be granted: %s %v", reason, err)
	}
}

// Guest share actions are Known so the node can dispatch them, but they
// are not grants: the default set, Any, and the account grants never
// cover them, and they cannot be written into a device's grants.
func TestGuestActionsNotInAny(t *testing.T) {
	s := DefaultSet()
	f := newFixture(t, s)
	d, err := f.v.Roster.SetGrants(f.id.ID(), []Action{Any}, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i, a := range GuestOnly {
		if !Known(a) || Grantable(a) || s[a] || d.Has(a) || DefaultAccount().Covers(a) {
			t.Fatalf("%s: known %v grantable %v default %v has %v covers %v", a, Known(a), Grantable(a), s[a], d.Has(a), DefaultAccount().Covers(a))
		}
		if reason, err := f.v.Verify(f.request(a, "nonce-guest-act-"+strconv.Itoa(i))); reason != "not-granted" || err == nil {
			t.Fatalf("%s under *: %s %v", a, reason, err)
		}
	}
	for _, a := range []Action{ShareCreate, ShareList, ShareRevoke} {
		if s[a] || !Grantable(a) || !d.Has(a) {
			t.Fatalf("owner %s: default %v grantable %v has %v", a, s[a], Grantable(a), d.Has(a))
		}
	}
}

// A share guest found via Guests may only pass GuestOnly actions.
func TestGuestCheckAllowsOnlyGuestActions(t *testing.T) {
	f := newFixture(t, DefaultSet())
	guest, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	const shareID = "share-guest-1"
	f.v.Guests = func(id string) (string, ed25519.PublicKey) {
		if id == guest.ID() {
			return shareID, guest.Public()
		}
		return "", nil
	}
	for i, a := range GuestOnly {
		req := protocol.Request{ID: "g-ok-" + strconv.Itoa(i), Action: string(a), Args: json.RawMessage(`{}`)}
		Sign(&req, guest, f.node, f.clock, "nonce-guest-ok-"+strconv.Itoa(i)+"xxxx")
		got, reason, err := f.v.Check(req)
		if err != nil || reason != "" || got != shareID {
			t.Fatalf("%s: share %q reason %s err %v", a, got, reason, err)
		}
	}
	for i, a := range []Action{ConversationsList, ConversationSend, ShareCreate, ShareList, ShareRevoke, CursorStatus} {
		req := protocol.Request{ID: "g-no-" + strconv.Itoa(i), Action: string(a), Args: json.RawMessage(`{}`)}
		Sign(&req, guest, f.node, f.clock, "nonce-guest-no-"+strconv.Itoa(i)+"xxxx")
		got, reason, err := f.v.Check(req)
		if err == nil || reason != "not-granted" || got != "" {
			t.Fatalf("%s: share %q reason %s err %v, want not-granted", a, got, reason, err)
		}
	}
}

// The auto-resume switch is in the default set of a device paired from now
// on; one paired before needs the grant, like any action added later.
func TestPolicyActionsNeedTheGrant(t *testing.T) {
	if !Known(PolicyGet) || !Known(PolicySet) {
		t.Fatal("policy.get and policy.set must be known actions")
	}
	before := DefaultSet()
	delete(before, PolicyGet)
	delete(before, PolicySet)
	f := newFixture(t, before)
	for i, a := range []Action{PolicyGet, PolicySet} {
		if reason, err := f.v.Verify(f.request(a, "nonce-policy-old-"+string(rune('a'+i)))); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
			t.Fatalf("%s for a device paired before: %s %v", a, reason, err)
		}
	}
	if _, err := f.v.Roster.SetGrants(f.id.ID(), []Action{PolicyGet, PolicySet}, nil); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(f.request(PolicySet, "nonce-policy-granted")); err != nil {
		t.Fatalf("policy.set once granted: %s %v", reason, err)
	}
}

// Offering subagents every model variant spends more, so a device paired
// now does not get it; granted by name it works.
func TestSubagentsSwitchNeedsItsOwnGrant(t *testing.T) {
	if !Known(CursorSubagentsSet) || !Grantable(CursorSubagentsSet) {
		t.Fatal("cursor.subagents.set must be known and grantable")
	}
	s := DefaultSet()
	if s[CursorSubagentsSet] || !s[PolicyGet] || !s[PolicySet] {
		t.Fatal("cursor.subagents.set is off by default, policy.get and policy.set on")
	}
	f := newFixture(t, s)
	if reason, err := f.v.Verify(f.request(CursorSubagentsSet, "nonce-subagents-01")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("default device: %s %v", reason, err)
	}
	if _, err := f.v.Roster.SetGrants(f.id.ID(), []Action{CursorSubagentsSet}, nil); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(f.request(CursorSubagentsSet, "nonce-subagents-02")); err != nil {
		t.Fatalf("granted: %s %v", reason, err)
	}
}

// moltenCaps are the actions a device holds only when they are written
// by name, in its own grants or the account grants.
var moltenCaps = []Action{"cursor.interaction.respond", "cursor.conversation.interrupt", CursorPatchFeature}

func TestDefaultSetMoltenOff(t *testing.T) {
	s := DefaultSet()
	for _, a := range moltenCaps {
		if !Known(a) || !Grantable(a) || s[a] || !slices.Contains(ByNameOnly, a) {
			t.Fatalf("%s: known %v grantable %v default %v by name %v", a, Known(a), Grantable(a), s[a], slices.Contains(ByNameOnly, a))
		}
	}
	f := newFixture(t, s)
	for i, a := range moltenCaps {
		if reason, err := f.v.Verify(f.request(a, "nonce-molten-def-"+strconv.Itoa(i))); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
			t.Fatalf("%s for a device with the default set: %s %v", a, reason, err)
		}
	}
}

// Every way a device comes to hold "*" or the account grants leaves the
// by-name actions out, including cursor.patch.feature: its own "*", the
// account's (written or the default of a missing file), pairing that
// inherits, adoption from the account roster, the default set of a
// passkey pairing, and a share guest.
func TestStarDoesNotCoverMoltenCaps(t *testing.T) {
	f := newFixture(t, Set{Any: true})
	refused := func(who string, d *Device, id *identity.Identity, tag string) {
		t.Helper()
		for i, a := range moltenCaps {
			if d.Has(a) {
				t.Fatalf("%s holds %s", who, a)
			}
			req := protocol.Request{ID: "m", Action: string(a), Args: json.RawMessage(`{}`)}
			Sign(&req, id, f.node, f.clock, "nonce-molten-"+tag+"-"+strconv.Itoa(i))
			if reason, err := f.v.Verify(req); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
				t.Fatalf("%s asks for %s: %s %v", who, a, reason, err)
			}
		}
	}
	for _, a := range moltenCaps {
		if DefaultAccount().Covers(a) || (AccountGrants{Grants: []Action{Any}}).Covers(a) {
			t.Fatalf("the account's * covers %s", a)
		}
	}
	star := f.v.Roster.Get(f.id.ID())
	if !star.Has(CursorPatch) {
		t.Fatal("* no longer covers the rest")
	}
	refused("a device holding *", star, f.id, "star")

	// pairing with the code or a link: inherits, account file missing.
	// cursor.patch.feature is one of moltenCaps, so this refuses it too.
	if _, err := os.Stat(filepath.Join(f.dir, AccountFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("account grants file present: %v", err)
	}
	linked, _ := identity.Generate()
	d, err := f.v.Roster.AddInheriting("tablet", linked.Public(), KeyNonExportable, t0)
	if err != nil || !d.Has(FSFind) {
		t.Fatalf("inheriting device: %+v %v", d, err)
	}
	refused("an inheriting device, account file missing", d, linked, "missing")

	// the account file says * in so many words
	if err := writeFile(filepath.Join(f.dir, AccountFile), `{"grants":["*"]}`); err != nil {
		t.Fatal(err)
	}
	refused("an inheriting device, account *", f.v.Roster.Get(linked.ID()), linked, "acct-star")

	// adopted from the account roster
	adopted, _ := identity.Generate()
	if d, err = f.v.Roster.AddFromAccount("from pool", adopted.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	refused("a device adopted from the account roster", d, adopted, "adopted")

	// an inheriting device that also holds * of its own
	both, _ := identity.Generate()
	if _, err = f.v.Roster.AddInheriting("both", both.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	if d, err = f.v.Roster.SetGrants(both.ID(), []Action{Any}, nil); err != nil {
		t.Fatal(err)
	}
	refused("an inheriting device with * of its own", d, both, "both")

	// a passkey pairing: its own copy of the default set
	pk, _ := identity.Generate()
	if d, err = f.v.Roster.AddStored("passkey phone", pk.Public(), DefaultSet(), KeyNonExportable, t0); err != nil {
		t.Fatal(err)
	}
	refused("a device paired with a passkey", d, pk, "passkey")

	// a share guest
	guest, _ := identity.Generate()
	f.v.Guests = func(id string) (string, ed25519.PublicKey) {
		if id == guest.ID() {
			return "share-molten", guest.Public()
		}
		return "", nil
	}
	for i, a := range moltenCaps {
		req := protocol.Request{ID: "g", Action: string(a), Args: json.RawMessage(`{}`)}
		Sign(&req, guest, f.node, f.clock, "nonce-molten-guest-"+strconv.Itoa(i))
		if share, reason, err := f.v.Check(req); err == nil || reason != "not-granted" || share != "" {
			t.Fatalf("a share guest asks for %s: %q %s %v", a, share, reason, err)
		}
	}
}

// Named, the two actions work: in the account grants, in a device's own
// grants (written even when the device holds *), and on an inheriting
// device. Taking the name away takes them away again.
func TestByNameGrantWorks(t *testing.T) {
	f := newFixture(t, Set{Any: true})
	plain, _ := identity.Generate()
	if _, err := f.v.Roster.Add("plain", plain.Public(), DefaultSet(), t0); err != nil {
		t.Fatal(err)
	}
	inh, _ := identity.Generate()
	if _, err := f.v.Roster.AddInheriting("tablet", inh.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	other, _ := identity.Generate()
	if _, err := f.v.Roster.AddInheriting("other", other.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	allowed := func(who string, id *identity.Identity, tag string) {
		t.Helper()
		for i, a := range moltenCaps {
			req := protocol.Request{ID: "m", Action: string(a), Args: json.RawMessage(`{}`)}
			Sign(&req, id, f.node, f.clock, "nonce-named-"+tag+"-"+strconv.Itoa(i))
			if reason, err := f.v.Verify(req); err != nil {
				t.Fatalf("%s asks for %s: %s %v", who, a, reason, err)
			}
		}
	}
	held := func(id *identity.Identity) bool {
		d := f.v.Roster.Get(id.ID())
		for _, a := range moltenCaps {
			if d.Has(a) {
				return true
			}
		}
		return false
	}

	// on the device that holds *: the names are written, not taken as covered
	d, err := f.v.Roster.SetGrants(f.id.ID(), moltenCaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range moltenCaps {
		if !slices.Contains(d.Grants, a) || !d.Has(a) {
			t.Fatalf("named %s next to *: %+v", a, d)
		}
	}
	allowed("the device holding * and the names", f.id, "star")
	if held(plain) || held(inh) || held(other) {
		t.Fatal("a device that was not named holds them")
	}

	// on an inheriting device under the account's *
	if d, err = f.v.Roster.SetGrants(inh.ID(), moltenCaps, nil); err != nil {
		t.Fatal(err)
	}
	for _, a := range moltenCaps {
		if !slices.Contains(d.Grants, a) || !d.Has(a) {
			t.Fatalf("named %s on an inheriting device: %+v", a, d)
		}
	}
	allowed("an inheriting device named", inh, "inh")
	if held(other) {
		t.Fatal("the other inheriting device holds them")
	}
	again, err := LoadRoster(filepath.Join(f.dir, "devices.json"))
	if err != nil || !again.Get(inh.ID()).Has(moltenCaps[0]) || again.Get(other.ID()).Has(moltenCaps[0]) {
		t.Fatalf("after a reload: %v", err)
	}

	// taken away by name: gone, and nothing is written as a denial
	if d, err = f.v.Roster.SetGrants(inh.ID(), nil, moltenCaps); err != nil {
		t.Fatal(err)
	}
	if held(inh) || len(d.Denied) != 0 || len(d.Grants) != 0 {
		t.Fatalf("ungranted: %+v", d)
	}
	// * taken away from a device leaves the names
	if d, err = f.v.Roster.SetGrants(f.id.ID(), nil, []Action{Any}); err != nil {
		t.Fatal(err)
	}
	if d.Has(Any) || d.Has(CursorPatch) || !d.Has(moltenCaps[0]) || !d.Has(moltenCaps[1]) || !d.Has(CursorPatchFeature) {
		t.Fatalf("after * goes: %+v", d)
	}

	// in the account grants: every inheriting device, no other
	g, err := f.v.Roster.SetAccount(moltenCaps, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range moltenCaps {
		if !slices.Contains(g.Grants, a) || !g.Covers(a) {
			t.Fatalf("account named %s: %+v", a, g)
		}
	}
	allowed("an inheriting device, account named", other, "acct")
	allowed("the other inheriting device, account named", inh, "acct2")
	if held(plain) {
		t.Fatal("a device with grants of its own took the account's names")
	}
	// taken out of the account under *: gone, and not an exception
	if g, err = f.v.Roster.SetAccount(nil, moltenCaps); err != nil {
		t.Fatal(err)
	}
	if len(g.Except) != 0 || held(other) || !f.v.Roster.Get(other.ID()).Has(CursorPatch) {
		t.Fatalf("account ungranted: %+v", g)
	}
}

// A by-name action named on an inheriting device is the device's own even
// while the account names it too: taking it out of the account leaves the
// device holding it, and only taking it from the device takes it away.
func TestByNameGrantSurvivesAccountUngrant(t *testing.T) {
	f := newFixture(t, DefaultSet())
	inh, _ := identity.Generate()
	if _, err := f.v.Roster.AddInheriting("tablet", inh.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	a := moltenCaps[0]
	if _, err := f.v.Roster.SetAccount([]Action{a}, nil); err != nil {
		t.Fatal(err)
	}
	// a denial first, so granting has to lift it as well
	if d, err := f.v.Roster.SetGrants(inh.ID(), nil, []Action{a}); err != nil || d.Has(a) || !slices.Contains(d.Denied, a) {
		t.Fatalf("denied under the account's name: %+v %v", d, err)
	}
	d, err := f.v.Roster.SetGrants(inh.ID(), []Action{a}, nil)
	if err != nil || !slices.Contains(d.Grants, a) || slices.Contains(d.Denied, a) || !d.Has(a) {
		t.Fatalf("named on the device while the account names it: %+v %v", d, err)
	}
	if _, err := f.v.Roster.SetAccount(nil, []Action{a}); err != nil {
		t.Fatal(err)
	}
	if d = f.v.Roster.Get(inh.ID()); !d.Has(a) {
		t.Fatalf("the account's ungrant took the device's own name: %+v", d)
	}
	if reason, err := f.v.Verify(signedBy(f, inh, a, "nonce-survive-0001")); err != nil {
		t.Fatalf("%s after the account's ungrant: %s %v", a, reason, err)
	}
	if d, err = f.v.Roster.SetGrants(inh.ID(), nil, []Action{a}); err != nil || d.Has(a) || slices.Contains(d.Grants, a) {
		t.Fatalf("ungranted on the device: %+v %v", d, err)
	}
	if reason, err := f.v.Verify(signedBy(f, inh, a, "nonce-survive-0002")); !errors.Is(err, ErrUnauthorized) || reason != "not-granted" {
		t.Fatalf("%s after the device's ungrant: %s %v", a, reason, err)
	}
}

func signedBy(f *fixture, id *identity.Identity, a Action, nonce string) protocol.Request {
	req := protocol.Request{ID: "s", Action: string(a), Args: json.RawMessage(`{}`)}
	Sign(&req, id, f.node, f.clock, nonce)
	return req
}

// A device moved onto the account grants keeps the by-name actions it was
// granted: they were given to it alone, and the account's * never gives them.
func TestInheritKeepsByNameGrants(t *testing.T) {
	grants := DefaultSet()
	grants[PasskeyRegister], grants[CursorPatch] = true, true
	for _, a := range moltenCaps {
		grants[a] = true
	}
	f := newFixture(t, grants)
	d, err := f.v.Roster.Inherit(f.id.ID())
	if err != nil {
		t.Fatal(err)
	}
	want := []Action{"cursor.conversation.interrupt", "cursor.interaction.respond", CursorPatchFeature, PasskeyRegister}
	if !d.Inherit || !slices.Equal(d.Grants, want) || !d.Has(FSFind) || !d.Has(moltenCaps[0]) || !d.Has(moltenCaps[1]) || !d.Has(CursorPatchFeature) {
		t.Fatalf("inherit: %+v", d)
	}
	for i, a := range moltenCaps {
		if reason, err := f.v.Verify(f.request(a, "nonce-inherit-named-"+strconv.Itoa(i))); err != nil {
			t.Fatalf("%s after inherit: %s %v", a, reason, err)
		}
	}
	// a device holding * and one of them keeps both
	both := newFixture(t, Set{Any: true, moltenCaps[1]: true, CursorPatch: true, CursorPatchFeature: true})
	if d, err = both.v.Roster.Inherit(both.id.ID()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(d.Grants, []Action{Any, moltenCaps[1], CursorPatchFeature}) || d.Has(moltenCaps[0]) || !d.Has(moltenCaps[1]) || !d.Has(CursorPatchFeature) {
		t.Fatalf("inherit with *: %+v", d)
	}
}

func TestDynamicActions(t *testing.T) {
	good := Action("plugin.ab.switch")
	if Known(good) {
		t.Fatal("unregistered plugin action must not be known")
	}
	for _, bad := range []Action{"plugin.list", "plugin.A.switch", "plugin.a.Switch", "plugin.ab.", "plugin.a.b", "spend.ab.buy", "plugin.ab.switch.extra"} {
		if err := RegisterDynamic(bad); err == nil {
			t.Fatalf("registered %q", bad)
		}
	}
	if err := RegisterDynamic(good); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { UnregisterDynamic(good) })
	if !Known(good) || !IsDynamic(good) {
		t.Fatal("registered plugin action must be known")
	}
	if DefaultSet()[good] {
		t.Fatal("a plugin action must not be in the default grant set")
	}
	if got := Dynamic(); len(got) != 1 || got[0] != good {
		t.Fatalf("dynamic list: %v", got)
	}
	roster, err := LoadRoster(filepath.Join(t.TempDir(), "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	dev, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	added, err := roster.Add("phone", dev.Public(), DefaultSet(), t0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roster.SetGrants(added.ID, []Action{good}, nil); err != nil {
		t.Fatal(err)
	}
	UnregisterDynamic(good)
	if Known(good) || len(Dynamic()) != 0 {
		t.Fatal("unregistered plugin action still known")
	}
}
