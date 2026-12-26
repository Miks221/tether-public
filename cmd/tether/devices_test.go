package main

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
)

// addDevice enrols a fresh identity in the devices.json the node of
// clientCfg uses, as pairing would.
func addDevice(t *testing.T, clientCfg, name string, grants capability.Set) (*identity.Identity, string) {
	t.Helper()
	cfg, err := config.Load(clientCfg)
	if err != nil {
		t.Fatal(err)
	}
	roster, err := capability.LoadRoster(cfg.DevicesPath())
	if err != nil {
		t.Fatal(err)
	}
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := roster.Add(name, id.Public(), grants, time.Now()); err != nil {
		t.Fatal(err)
	}
	return id, cfg.DevicesPath()
}

func TestCLIDevicesListAndRevoke(t *testing.T) {
	_, _, cfg := startCLINode(t)
	if code, out, _ := tether(t, "", "devices", "list", "--config", cfg); code != 0 || !strings.Contains(out, "no paired devices") {
		t.Fatalf("empty roster: %d %s", code, out)
	}
	phone, devices := addDevice(t, cfg, "test phone", capability.DefaultSet())
	laptop, _ := addDevice(t, cfg, "test laptop", capability.Set{capability.ConversationsList: true, capability.FSFind: true})

	code, out, errOut := tether(t, "", "devices", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, phone.ID()) || !strings.Contains(out, "test phone") || !strings.Contains(out, "default") ||
		!strings.Contains(out, laptop.ID()) || !strings.Contains(out, "conversations.list,fs.find") {
		t.Fatalf("list: %d\n%s%s", code, out, errOut)
	}
	code, out, _ = tether(t, "", "devices", "list", "--config", cfg, "--json")
	var list []struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		PairedAt int64    `json:"paired_at"`
		Grants   []string `json:"grants"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 || list[0].PairedAt == 0 || len(list[0].Grants) == 0 {
		t.Fatalf("--json: %d %s", code, out)
	}

	// flags may come before or after the id
	code, out, errOut = tether(t, "", "devices", "revoke", phone.ID(), "--config", cfg)
	if code != 0 || !strings.Contains(out, "revoked "+phone.ID()) {
		t.Fatalf("revoke: %d %s%s", code, out, errOut)
	}
	if raw, _ := os.ReadFile(devices); strings.Contains(string(raw), phone.ID()) || !strings.Contains(string(raw), laptop.ID()) {
		t.Fatalf("devices.json after revoke:\n%s", raw)
	}
	if code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, phone.ID()); code != 1 || !strings.Contains(errOut, "not in the roster") {
		t.Fatalf("revoke twice: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, "dev_nope"); code != 1 || !strings.Contains(errOut, "bad_request") {
		t.Fatalf("malformed id: %d %s", code, errOut)
	}
	for _, args := range [][]string{
		{"devices"},
		{"devices", "frobnicate"},
		{"devices", "revoke", "--config", cfg},
		{"devices", "revoke", "--config", cfg, laptop.ID(), "extra"},
		{"devices", "list", "--config", cfg, "extra"},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}

	// a broken devices.json is reported: every remote request is refused
	if err := os.WriteFile(devices, []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut = tether(t, "", "devices", "list", "--config", cfg); code != 1 || !strings.Contains(errOut, "refused") {
		t.Fatalf("broken roster: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, laptop.ID()); code != 1 || !strings.Contains(errOut, "not changed") {
		t.Fatalf("revoke on a broken roster: %d %s", code, errOut)
	}
	if raw, _ := os.ReadFile(devices); string(raw) != "{broken" {
		t.Fatalf("the broken file was rewritten: %s", raw)
	}
}

func TestCLIDevicesGrantAndUngrant(t *testing.T) {
	_, _, cfg := startCLINode(t)
	phone, devices := addDevice(t, cfg, "test phone", capability.DefaultSet())
	code, out, errOut := tether(t, "", "devices", "grant", phone.ID(), "cursor.patch", "fs.find", "--config", cfg)
	if code != 0 || !strings.Contains(out, "cursor.patch") || !strings.Contains(out, "fs.find") {
		t.Fatalf("grant: %d %s%s", code, out, errOut)
	}
	if raw, _ := os.ReadFile(devices); !strings.Contains(string(raw), `"cursor.patch"`) {
		t.Fatalf("devices.json after grant:\n%s", raw)
	}
	code, out, errOut = tether(t, "", "devices", "ungrant", "--config", cfg, phone.ID(), "cursor.patch")
	if code != 0 || strings.Contains(out, "cursor.patch") || !strings.Contains(out, "fs.find") {
		t.Fatalf("ungrant: %d %s%s", code, out, errOut)
	}
	for _, args := range [][]string{
		{"devices", "grant", "--config", cfg, phone.ID()},
		{"devices", "grant", "--config", cfg, phone.ID(), "shell.exec"},
		{"devices", "grant", "--config", cfg},
	} {
		if code, _, _ := tether(t, "", args...); code != 2 {
			t.Fatalf("%v: exit %d, want usage error 2", args, code)
		}
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, "dev_AAAAAAAAAAAAAAAAAAAAAAAA", "fs.find"); code != 1 || !strings.Contains(errOut, "not in the roster") {
		t.Fatalf("unknown device: %d %s", code, errOut)
	}
	if code, _, errOut = tether(t, "", "devices", "grant", "--config", cfg, "--node", "https://127.0.0.1:1", phone.ID(), "fs.find"); code != 2 {
		t.Fatalf("--node: %d %s", code, errOut)
	}
}

func TestCLIDevicesWhenNodeIsDown(t *testing.T) {
	cfg, _ := writeTestConfig(t, freeAddr(t))
	for _, args := range [][]string{{"devices", "list", "--config", cfg}, {"devices", "revoke", "--config", cfg, "dev_AAAAAAAAAAAAAAAAAAAAAAAA"}} {
		if code, _, errOut := tether(t, "", args...); code != 1 || !strings.Contains(errOut, "node is not running") {
			t.Fatalf("%v: %d %s", args, code, errOut)
		}
	}
}

// "*" is granted and taken away like an action; the list and the answers
// say that the device has every action.
func TestCLIDevicesGrantEveryAction(t *testing.T) {
	_, _, cfg := startCLINode(t)
	phone, devices := addDevice(t, cfg, "test phone", capability.DefaultSet())
	code, out, errOut := tether(t, "", "devices", "grant", phone.ID(), "*", "--config", cfg)
	if code != 0 || !strings.Contains(out, "now has every action") {
		t.Fatalf("grant: %d %s%s", code, out, errOut)
	}
	if raw, _ := os.ReadFile(devices); !strings.Contains(string(raw), `"*"`) {
		t.Fatalf("devices.json after grant:\n%s", raw)
	}
	if code, out, errOut = tether(t, "", "devices", "list", "--config", cfg); code != 0 || !strings.Contains(out, "every action (*)") {
		t.Fatalf("list: %d %s%s", code, out, errOut)
	}
	// one action taken away under it: said, since the device may still ask for it
	code, out, errOut = tether(t, "", "devices", "ungrant", "--config", cfg, phone.ID(), "conversation.send")
	if code != 0 || !strings.Contains(out, "still allowed") || !strings.Contains(out, "tether devices ungrant "+phone.ID()) {
		t.Fatalf("ungrant under the grant: %d %s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "devices", "ungrant", "--config", cfg, phone.ID(), "*")
	if code != 0 || strings.Contains(out, "every action") || strings.Contains(out, " conversation.send ") || !strings.Contains(out, " conversation.read ") || !strings.Contains(out, "conversations.list") {
		t.Fatalf("ungrant: %d %s%s", code, out, errOut)
	}
	if raw, _ := os.ReadFile(devices); strings.Contains(string(raw), `"*"`) {
		t.Fatalf("devices.json after ungrant:\n%s", raw)
	}
	if code, out, _ = tether(t, "", "capabilities", "--config", cfg); code != 0 || !strings.Contains(out, `the grant "*" stands for every action`) {
		t.Fatalf("capabilities: %d %s", code, out)
	}
}

func TestDeviceRefResolution(t *testing.T) {
	called := 0
	call := func(string, any) (json.RawMessage, error) {
		called++
		return nil, errors.New("listed")
	}
	got, err := resolveDeviceRef(call, " dev_aaaaaaaaaaaaaaaaaaaaaaaa ")
	if err != nil || got != "dev_AAAAAAAAAAAAAAAAAAAAAAAA" || called != 0 {
		t.Fatalf("full id %q %v called %d", got, err, called)
	}
	got, err = resolveDeviceRef(call, "dev_nope")
	if err != nil || got != "dev_nope" || called != 0 {
		t.Fatalf("malformed %q %v called %d", got, err, called)
	}
	raw := json.RawMessage(`[{"id":"dev_AAAAAAAAAAAAAAAAAAAAAAAA","name":"书房","short":"AAAAA"},{"id":"dev_BBBBBBBBBBBBBBBBBBBBBBBB","name":"阳台","short":"BBBB"}]`)
	got, err = matchDeviceShort("aaaaa", raw)
	if err != nil || got != "dev_AAAAAAAAAAAAAAAAAAAAAAAA" {
		t.Fatalf("unique %q %v", got, err)
	}
	_, err = matchDeviceShort("AAAA", raw)
	var use cliUsage
	if !errors.As(err, &use) || !strings.Contains(err.Error(), "书房（AAAAA）") || !strings.Contains(err.Error(), "阳台（BBBB）") || strings.Contains(err.Error(), "dev_A") {
		t.Fatalf("unknown: %v", err)
	}
	both := json.RawMessage(`[{"id":"dev_AAAAAAAAAAAAAAAAAAAAAAAA","name":"书房","short":"ABCD"},{"id":"dev_BBBBBBBBBBBBBBBBBBBBBBBB","name":"阳台","short":"abcd"}]`)
	_, err = matchDeviceShort("Abcd", both)
	if !errors.As(err, &use) || !strings.Contains(err.Error(), "matches more than one") || !strings.Contains(err.Error(), "书房（ABCD）") || !strings.Contains(err.Error(), "阳台（ABCD）") {
		t.Fatalf("ambiguous: %v", err)
	}
	_, err = resolveDeviceRef(func(string, any) (json.RawMessage, error) {
		return nil, errors.New("node is not running")
	}, "ABCD")
	if err == nil || errors.As(err, &use) || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("list failure: %v", err)
	}
}

func TestCLIDeviceShort(t *testing.T) {
	_, _, cfg := startCLINode(t)
	phone, devices := addDevice(t, cfg, "书房", capability.DefaultSet())
	laptop, _ := addDevice(t, cfg, "阳台", capability.DefaultSet())
	code, out, errOut := tether(t, "", "devices", "list", "--config", cfg, "--json")
	var list []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Short string `json:"short"`
	}
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list) != 2 {
		t.Fatalf("json: %d %s%s", code, out, errOut)
	}
	shorts := map[string]string{}
	for _, row := range list {
		shorts[row.ID] = row.Short
	}
	want := identity.ShortIDs([]string{phone.ID(), laptop.ID()})
	if shorts[phone.ID()] != want[phone.ID()] || shorts[laptop.ID()] != want[laptop.ID()] || shorts[phone.ID()] == "" {
		t.Fatalf("shorts %v want %v", shorts, want)
	}
	code, out, errOut = tether(t, "", "devices", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "SHORT") || !strings.Contains(out, shorts[phone.ID()]) || !strings.Contains(out, "书房") {
		t.Fatalf("column: %d\n%s%s", code, out, errOut)
	}

	code, out, errOut = tether(t, "", "devices", "grant", strings.ToLower(shorts[phone.ID()]), "fs.find", "--config", cfg)
	if code != 0 || !strings.Contains(out, phone.ID()) || !strings.Contains(out, "fs.find") {
		t.Fatalf("grant by short: %d %s%s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "devices", "ungrant", "--config", cfg, strings.ToLower(shorts[phone.ID()]), "fs.find")
	if code != 0 || strings.Contains(out, "fs.find") || !strings.Contains(out, phone.ID()) {
		t.Fatalf("ungrant by short: %d %s%s", code, out, errOut)
	}
	code, _, errOut = tether(t, "", "devices", "share", "--config", cfg, strings.ToLower(shorts[phone.ID()]))
	if code != 1 || !strings.Contains(errOut, phone.ID()) || !strings.Contains(errOut, "grants of its own") || strings.Contains(errOut, "not a short number") {
		t.Fatalf("share by short: %d %s", code, errOut)
	}
	code, out, errOut = tether(t, "", "devices", "inherit", strings.ToLower(shorts[phone.ID()]), "--config", cfg)
	if code != 0 || !strings.Contains(out, phone.ID()) {
		t.Fatalf("inherit by short: %d %s%s", code, out, errOut)
	}

	code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, "0000")
	if code != 2 || !strings.Contains(errOut, "书房（"+shorts[phone.ID()]+"）") || !strings.Contains(errOut, "阳台（"+shorts[laptop.ID()]+"）") {
		t.Fatalf("unknown: %d %s", code, errOut)
	}
	prefix := shorts[laptop.ID()][:3]
	code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, prefix)
	if code != 2 || !strings.Contains(errOut, "阳台（"+shorts[laptop.ID()]+"）") {
		t.Fatalf("prefix: %d %s", code, errOut)
	}
	if raw, _ := os.ReadFile(devices); !strings.Contains(string(raw), phone.ID()) || !strings.Contains(string(raw), laptop.ID()) {
		t.Fatalf("a missed short number changed the roster:\n%s", raw)
	}

	code, out, errOut = tether(t, "", "devices", "revoke", strings.ToLower(shorts[laptop.ID()]), "--config", cfg)
	if code != 0 || !strings.Contains(out, "revoked "+laptop.ID()) {
		t.Fatalf("revoke by short: %d %s%s", code, out, errOut)
	}
	if raw, _ := os.ReadFile(devices); strings.Contains(string(raw), laptop.ID()) || !strings.Contains(string(raw), phone.ID()) {
		t.Fatalf("revoke by short changed the wrong device:\n%s", raw)
	}
	if code, _, errOut = tether(t, "", "devices", "revoke", "--config", cfg, "dev_nope"); code != 1 || !strings.Contains(errOut, "bad_request") {
		t.Fatalf("malformed id: %d %s", code, errOut)
	}
	code, out, errOut = tether(t, "", "devices", "revoke", "--config", cfg, strings.ToLower(phone.ID()))
	if code != 0 || !strings.Contains(out, "revoked "+phone.ID()) {
		t.Fatalf("lowercase id: %d %s%s", code, out, errOut)
	}
}
