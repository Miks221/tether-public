package capability

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/identity"
)

// handEdit rewrites devices.json keeping only the entries keep accepts, the
// way an owner would delete a device in an editor.
func handEdit(t *testing.T, path string, keep func(id string) bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list []map[string]any
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, d := range list {
		if keep(d["id"].(string)) {
			out = append(out, d)
		}
	}
	body, _ := json.MarshalIndent(out, "", "    ")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRosterFollowsHandEdits(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, "devices.json")
	if _, err := f.v.Roster.Add("laptop", f.other.Public(), DefaultSet(), t0); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-before-edit")); err != nil {
		t.Fatalf("paired device refused: %s", reason)
	}
	handEdit(t, path, func(id string) bool { return id != f.id.ID() })
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-after-edit1")); !errors.Is(err, ErrUnauthorized) || reason != "unknown-device" {
		t.Fatalf("a device deleted by hand still works: %s %v", reason, err)
	}
	// pairing another device must not write the deleted one back
	third, _ := identity.Generate()
	if _, err := f.v.Roster.Add("tablet", third.Public(), DefaultSet(), t0); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Contains(string(raw), f.id.ID()) || !strings.Contains(string(raw), f.other.ID()) || !strings.Contains(string(raw), third.ID()) {
		t.Fatalf("devices.json after pairing:\n%s", raw)
	}
	if f.v.Roster.Get(f.id.ID()) != nil {
		t.Fatal("the deleted device came back")
	}
	// a removed file is an empty roster, not an error
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if list, err := f.v.Roster.Devices(); err != nil || len(list) != 0 {
		t.Fatalf("missing file: %v %v", list, err)
	}
}

func TestUnreadableRosterFailsClosed(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, "devices.json")
	good, _ := os.ReadFile(path)
	broken := []string{`[{"id":`, `[null]`, `{"id":"x"}`, `[{"id":"dev_FORGED","public_key":"` + identity.EncodePublic(f.id.Public()) + `"}]`}
	for i, body := range broken {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-broken-000"+string(rune('a'+i)))); !errors.Is(err, ErrUnauthorized) || reason != "roster-unreadable" {
			t.Fatalf("%q: %s %v", body, reason, err)
		}
		if _, err := f.v.Roster.Devices(); err == nil {
			t.Fatalf("%q: Devices must report the broken file", body)
		}
		other, _ := identity.Generate()
		if _, err := f.v.Roster.Add("x", other.Public(), DefaultSet(), t0); err == nil {
			t.Fatalf("%q: pairing wrote over a broken roster", body)
		}
		if err := f.v.Roster.Revoke(f.id.ID()); err == nil || errors.Is(err, ErrNoDevice) {
			t.Fatalf("%q: revoke on a broken roster: %v", body, err)
		}
		if raw, _ := os.ReadFile(path); string(raw) != body {
			t.Fatalf("%q: the broken file was rewritten: %s", body, raw)
		}
	}
	// fixed again: the device works without a restart
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-fixed-00001")); err != nil {
		t.Fatalf("restored roster: %s", reason)
	}
	// a UTF-8 BOM (some Windows editors) and a blank file are fine
	if err := os.WriteFile(path, append([]byte("\xef\xbb\xbf"), good...), 0o600); err != nil {
		t.Fatal(err)
	}
	if f.v.Roster.Get(f.id.ID()) == nil {
		t.Fatal("roster with a BOM not read")
	}
	if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if list, err := f.v.Roster.Devices(); err != nil || len(list) != 0 {
		t.Fatalf("blank file: %v %v", list, err)
	}
}

func TestRevokeUnknownDevice(t *testing.T) {
	f := newFixture(t, DefaultSet())
	if err := f.v.Roster.Revoke(f.other.ID()); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("unknown id: %v", err)
	}
	if err := f.v.Roster.Revoke(f.id.ID()); err != nil {
		t.Fatal(err)
	}
	if err := f.v.Roster.Revoke(f.id.ID()); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("second revoke: %v", err)
	}
}

// A grant change takes effect on the device's next request and survives a
// reload; unknown actions, unknown devices and a broken file change nothing.
func TestSetGrants(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, "devices.json")
	if reason, err := f.v.Verify(f.request(CursorPatch, "nonce-grant-00001")); reason != "not-granted" || err == nil {
		t.Fatalf("cursor.patch before the grant: %s %v", reason, err)
	}
	d, err := f.v.Roster.SetGrants(f.id.ID(), []Action{CursorPatch}, nil)
	if err != nil || !d.grants()[CursorPatch] || len(d.Grants) != len(DefaultSet())+1 {
		t.Fatalf("grant: %+v %v", d, err)
	}
	if reason, err := f.v.Verify(f.request(CursorPatch, "nonce-grant-00002")); err != nil {
		t.Fatalf("cursor.patch after the grant: %s", reason)
	}
	again, err := LoadRoster(path)
	if err != nil || !again.Get(f.id.ID()).grants()[CursorPatch] {
		t.Fatalf("after a reload: %v", err)
	}
	// removal wins over an add of the same action
	if d, err := f.v.Roster.SetGrants(f.id.ID(), []Action{CursorPatch}, []Action{CursorPatch, ConversationSend}); err != nil || d.grants()[CursorPatch] || d.grants()[ConversationSend] {
		t.Fatalf("ungrant: %+v %v", d, err)
	}
	if reason, _ := f.v.Verify(f.request(ConversationSend, "nonce-grant-00003")); reason != "not-granted" {
		t.Fatalf("conversation.send after the ungrant: %s", reason)
	}
	before, _ := os.ReadFile(path)
	if _, err := f.v.Roster.SetGrants(f.id.ID(), []Action{"shell.exec"}, nil); !errors.Is(err, ErrUnknownAction) {
		t.Fatalf("unknown action: %v", err)
	}
	if _, err := f.v.Roster.SetGrants(f.other.ID(), []Action{CursorPatch}, nil); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("unknown device: %v", err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Fatal("a refused change rewrote devices.json")
	}
	if err := os.WriteFile(path, []byte(`[{"id":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := f.v.Roster.SetGrants(f.id.ID(), []Action{CursorPatch}, nil); err == nil || errors.Is(err, ErrNoDevice) {
		t.Fatalf("grant on a broken roster: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != `[{"id":` {
		t.Fatalf("the broken file was rewritten: %s", raw)
	}
}

// The roster takes no key of small order and no key that is not encoded
// canonically, whichever entry pairs it, and keeps how a device stores its
// key across a reload.
func TestRosterRefusesWeakKeysAndKeepsKeyStorage(t *testing.T) {
	f := newFixture(t, DefaultSet())
	identityPoint := make([]byte, 32)
	identityPoint[0] = 1
	if _, err := f.v.Roster.Add("weak", identityPoint, DefaultSet(), t0); !errors.Is(err, ErrWeakKey) {
		t.Fatalf("Add took the identity point: %v", err)
	}
	if _, err := f.v.Roster.AddStored("weak", identityPoint, DefaultSet(), KeyNonExportable, t0); !errors.Is(err, ErrWeakKey) {
		t.Fatalf("AddStored took the identity point: %v", err)
	}
	if _, err := f.v.Roster.AddStored("phone", f.other.Public(), DefaultSet(), "in-a-drawer", t0); err == nil {
		t.Fatal("AddStored took an unknown key storage")
	}
	if f.v.Roster.Get(identity.DeviceID(identityPoint)) != nil {
		t.Fatal("a refused key is in the roster")
	}
	if _, err := f.v.Roster.AddStored("phone", f.other.Public(), DefaultSet(), KeyNonExportable, t0); err != nil {
		t.Fatal(err)
	}
	again, err := LoadRoster(filepath.Join(f.dir, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	if d := again.Get(f.other.ID()); d == nil || d.KeyStorage != KeyNonExportable {
		t.Fatalf("after a reload: %+v", d)
	}
	if d := again.Get(f.id.ID()); d == nil || d.KeyStorage != "" {
		t.Fatalf("a device paired without a key storage: %+v", d)
	}
}

// The grant "*" stands for every action but those of ByNameOnly: the ones
// outside the default set, a plugin's while it is registered, and none that
// the node does not know.
// It is a grant of its own, taken away like any other, and nothing a
// request can name.
func TestTheGrantForEveryAction(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, "devices.json")
	if DefaultSet()[Any] || Known(Any) || knownStatic(Any) || IsDynamic(Any) {
		t.Fatal("the grant for every action is an action, or in the default set")
	}
	const plugged Action = "plugin.demo.edit"
	if err := RegisterDynamic(plugged); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { UnregisterDynamic(plugged) })
	for i, a := range []Action{AccountToken, ConfirmAnswer, CursorPatch, plugged} {
		if reason, err := f.v.Verify(f.request(a, fmt.Sprintf("nonce-any-before-%d", i))); reason != "not-granted" || err == nil {
			t.Fatalf("%s before the grant: %s %v", a, reason, err)
		}
	}
	d, err := f.v.Roster.SetGrants(f.id.ID(), []Action{Any}, nil)
	if err != nil || !d.Has(Any) || len(d.Grants) != len(DefaultSet())+1 {
		t.Fatalf("grant: %+v %v", d, err)
	}
	for i, a := range append(append([]Action{}, All...), plugged) {
		if guestOnly(a) || byNameOnly(a) {
			if d.Has(a) {
				t.Fatalf("%s is held under *", a)
			}
			if reason, err := f.v.Verify(f.request(a, fmt.Sprintf("nonce-any-guest-%d", i))); reason != "not-granted" || err == nil {
				t.Fatalf("%s under *: %s %v", a, reason, err)
			}
			continue
		}
		if !d.Has(a) {
			t.Fatalf("%s is not held", a)
		}
		if reason, err := f.v.Verify(f.request(a, fmt.Sprintf("nonce-any-after-%d", i))); err != nil {
			t.Fatalf("%s after the grant: %s", a, reason)
		}
	}
	// what the node does not know stays refused, the grant's own name included
	for i, a := range []Action{"shell.exec", "plugin.demo.gone", Any, "devices.grant"} {
		if reason, err := f.v.Verify(f.request(a, fmt.Sprintf("nonce-any-unknown-%d", i))); reason != "unknown-action" || !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%q with the grant: %s %v", a, reason, err)
		}
	}
	again, err := LoadRoster(path)
	if err != nil || !again.Get(f.id.ID()).Has(AccountToken) {
		t.Fatalf("after a reload: %v", err)
	}
	// taking one action away changes nothing while the grant stands; taking the grant away leaves the rest
	d, err = f.v.Roster.SetGrants(f.id.ID(), nil, []Action{ConversationSend})
	if err != nil || !d.Has(ConversationSend) || d.grants()[ConversationSend] {
		t.Fatalf("ungrant of one action under the grant: %+v %v", d, err)
	}
	d, err = f.v.Roster.SetGrants(f.id.ID(), nil, []Action{Any})
	if err != nil || d.Has(Any) || d.Has(AccountToken) || d.Has(ConversationSend) || !d.Has(ConversationsList) || len(d.Grants) != len(DefaultSet())-1 {
		t.Fatalf("ungrant: %+v %v", d, err)
	}
	if reason, _ := f.v.Verify(f.request(AccountToken, "nonce-any-gone-001")); reason != "not-granted" {
		t.Fatalf("account.token after the ungrant: %s", reason)
	}
	if reason, err := f.v.Verify(f.request(ConversationsList, "nonce-any-gone-002")); err != nil {
		t.Fatalf("conversations.list after the ungrant: %s", reason)
	}
}
