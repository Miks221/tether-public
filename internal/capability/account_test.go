package capability

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestAnInheritingDeviceHoldsTheAccountGrants(t *testing.T) {
	f := newFixture(t, DefaultSet())
	d, err := f.v.Roster.AddInheriting("tablet", f.other.Public(), KeyNonExportable, t0)
	if err != nil {
		t.Fatal(err)
	}
	if !d.Inherit || len(d.Grants) != 0 || !d.Has(FSFind) || !d.Has(CursorPatch) || d.Has(PasskeyRegister) || d.Has(Any) {
		t.Fatalf("by default the account grants every action but the per-device and by-name ones: %+v", d)
	}
	if legacy := f.v.Roster.Get(f.id.ID()); legacy.Inherit || legacy.Has(FSFind) {
		t.Fatal("a device with its own grants does not take the account's")
	}
	if _, err := f.v.Roster.SetAccount(nil, []Action{FSFind}); err != nil {
		t.Fatal(err)
	}
	if d = f.v.Roster.Get(f.other.ID()); d.Has(FSFind) || !d.Has(CursorPatch) {
		t.Fatalf("an exception of the account reaches the device at once: %+v", d)
	}
	g, _ := f.v.Roster.Account()
	if len(g.Except) != 1 || g.Except[0] != FSFind {
		t.Fatalf("account: %+v", g)
	}
	if _, err := f.v.Roster.SetAccount([]Action{PasskeyRegister}, nil); !errors.Is(err, ErrDeviceOnly) {
		t.Fatalf("passkey.register through the account: %v", err)
	}
	// narrowed to a named set: what was named stays, * goes
	if _, err := f.v.Roster.SetAccount([]Action{ConversationsList}, []Action{Any}); err != nil {
		t.Fatal(err)
	}
	if d = f.v.Roster.Get(f.other.ID()); !d.Has(ConversationsList) || d.Has(CursorPatch) {
		t.Fatalf("named account grants: %+v", d)
	}
}

func TestAnInheritingDeviceCanBeDeniedOrGrantedMore(t *testing.T) {
	f := newFixture(t, DefaultSet())
	if _, err := f.v.Roster.AddInheriting("tablet", f.other.Public(), "", t0); err != nil {
		t.Fatal(err)
	}
	id := f.other.ID()
	d, err := f.v.Roster.SetGrants(id, []Action{PasskeyRegister}, []Action{AccountToken})
	if err != nil {
		t.Fatal(err)
	}
	if !d.Has(PasskeyRegister) || d.Has(AccountToken) || !d.Has(FSFind) || len(d.Grants) != 1 || len(d.Denied) != 1 {
		t.Fatalf("own grant and denial on top of the account: %+v", d)
	}
	// a denial outlives a later account change, and a grant lifts it
	if _, err := f.v.Roster.SetAccount([]Action{AccountToken}, nil); err != nil {
		t.Fatal(err)
	}
	if f.v.Roster.Get(id).Has(AccountToken) {
		t.Fatal("the device's denial was dropped")
	}
	if d, _ = f.v.Roster.SetGrants(id, []Action{AccountToken}, nil); !d.Has(AccountToken) || len(d.Denied) != 0 {
		t.Fatalf("granting lifts the denial: %+v", d)
	}
	// written and read back
	again, err := LoadRoster(filepath.Join(f.dir, "devices.json"))
	if err != nil {
		t.Fatal(err)
	}
	if r := again.Get(id); r == nil || !r.Inherit || !r.Has(PasskeyRegister) || !r.Has(FSFind) {
		t.Fatalf("after a reload: %+v", r)
	}
}

func TestInheritKeepsOnlyWhatTheAccountNeverGrants(t *testing.T) {
	grants := DefaultSet()
	grants[PasskeyRegister], grants[CursorPatch] = true, true
	f := newFixture(t, grants)
	d, err := f.v.Roster.Inherit(f.id.ID())
	if err != nil {
		t.Fatal(err)
	}
	if !d.Inherit || len(d.Grants) != 1 || d.Grants[0] != PasskeyRegister || !d.Has(FSFind) {
		t.Fatalf("inherit: %+v", d)
	}
	if _, err := f.v.Roster.Inherit("dev_AAAAAAAAAAAAAAAAAAAAAAAA"); !errors.Is(err, ErrNoDevice) {
		t.Fatalf("unknown device: %v", err)
	}
}

func TestAnUnusableAccountFileRefusesEveryDevice(t *testing.T) {
	f := newFixture(t, DefaultSet())
	path := filepath.Join(f.dir, AccountFile)
	for _, bad := range []string{`{`, `{"grants":["*"],"except":["*"]}`, `{"grants":["passkey.register"]}`} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if reason, err := f.v.Verify(f.request(ConversationsList, "n-"+bad)); !errors.Is(err, ErrUnauthorized) {
			t.Fatalf("%s: a device was let in (%s)", bad, reason)
		}
		if _, err := f.v.Roster.SetAccount([]Action{FSFind}, nil); err == nil {
			t.Fatalf("%s: written over", bad)
		}
	}
	if err := os.WriteFile(path, []byte("  \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	other, _ := identity.Generate()
	d, err := f.v.Roster.AddInheriting("x", other.Public(), "", t0)
	if err != nil || !d.Has(FSFind) {
		t.Fatalf("a blank file is the default account: %+v %v", d, err)
	}
	if fi, err := os.Stat(path); err == nil {
		if _, err := f.v.Roster.SetAccount(nil, []Action{FSFind}); err != nil {
			t.Fatal(err)
		}
		if fi, err = os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("account grants file mode: %v %v", fi.Mode(), err)
		}
	}
}
