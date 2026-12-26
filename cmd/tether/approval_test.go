package main

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/approval"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/node"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestCLIApprovalStatusOff(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "approval", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "approval default (effective off), 0 qualified, 0 pending") {
		t.Fatalf("status: %d %s %s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "approval", "list", "--config", cfg)
	if code != 0 || !strings.Contains(out, "no approval requests") {
		t.Fatalf("list: %d %s %s", code, out, errOut)
	}
}

func TestCLIApprovalOnOffNoPhone(t *testing.T) {
	_, _, cfg := startCLINode(t)
	code, out, errOut := tether(t, "", "approval", "on", "--config", cfg)
	if code != 0 || !strings.Contains(out, "approval on") || !strings.Contains(errOut, approval.NoticeNoPhone) {
		t.Fatalf("on: %d %s %s", code, out, errOut)
	}
	loaded, _, _, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(loaded.ApprovalReadmePath()); err != nil {
		t.Fatalf("readme: %v", err)
	}
	code, out, errOut = tether(t, "", "pair", "--no-wait", "--json", "--config", cfg)
	if code != 0 || !strings.Contains(errOut, approval.NoticeNoPhone) || !strings.Contains(out, `"code"`) {
		t.Fatalf("pair with no phone: %d %s %s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "approval", "off", "--config", cfg)
	if code != 0 || !strings.Contains(out, "approval off") {
		t.Fatalf("escape off: %d %s %s", code, out, errOut)
	}
}

func TestCLIApprovalDefaultWithPhone(t *testing.T) {
	_, _, cfg := startCLINode(t)
	addQualifiedPhone(t, cfg)
	code, out, errOut := tether(t, "", "approval", "status", "--config", cfg)
	if code != 0 || !strings.Contains(out, "approval default (effective on), 1 qualified") {
		t.Fatalf("status: %d %s %s", code, out, errOut)
	}
	code, out, errOut = tether(t, "", "pair", "--no-wait", "--json", "--config", cfg)
	if code != 0 || !strings.Contains(errOut, approval.AgentNotice) || !strings.Contains(out, `"pending_approval"`) {
		t.Fatalf("default with phone: %d %s %s", code, out, errOut)
	}
}

func TestCLIApprovalNoWait(t *testing.T) {
	_, _, cfg := startCLINode(t)
	addQualifiedPhone(t, cfg)
	if code, out, errOut := tether(t, "", "approval", "on", "--config", cfg); code != 0 {
		t.Fatalf("on: %d %s %s", code, out, errOut)
	}
	code, out, errOut := tether(t, "", "pair", "--no-wait", "--json", "--config", cfg)
	if code != 0 || !strings.Contains(errOut, approval.AgentNotice) || !strings.Contains(out, `"pending_approval"`) {
		t.Fatalf("no-wait: %d %s %s", code, out, errOut)
	}
}

func TestCLIApprovalWait(t *testing.T) {
	n, _, cfg := startCLINode(t)
	loaded, _, _, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	phone := addQualifiedPhone(t, cfg)
	dummyID, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	roster, err := capability.LoadRoster(loaded.DevicesPath())
	if err != nil {
		t.Fatal(err)
	}
	dummy, err := roster.AddStored("dummy", dummyID.Public(), capability.DefaultSet(), "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := tether(t, "", "approval", "on", "--config", cfg); code != 0 {
		t.Fatalf("on: %d %s %s", code, out, errOut)
	}

	done := make(chan struct{})
	var waitCode int
	var waitOut, waitErr string
	go func() {
		waitCode, waitOut, waitErr = tether(t, "", "devices", "grant", dummy.ID, "*", "--config", cfg)
		close(done)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	var confirmID string
	for confirmID == "" {
		select {
		case <-ctx.Done():
			t.Fatal("no confirm")
		default:
		}
		res, err := n.Do(context.Background(), node.Caller{Remote: true, Device: phone}, string(capability.ConfirmList), json.RawMessage(`{}`))
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res)
		var list struct {
			Requests []struct {
				ID     string `json:"id"`
				Source string `json:"source"`
				State  string `json:"state"`
			} `json:"requests"`
		}
		_ = json.Unmarshal(raw, &list)
		for _, r := range list.Requests {
			if r.Source == "tether-auth" && r.State == "pending" && strings.HasPrefix(r.ID, "auth.") {
				confirmID = r.ID
				break
			}
		}
		if confirmID == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	body, _ := json.Marshal(map[string]any{"id": confirmID, "result": confirm.ResultApprove})
	if _, err := n.Do(context.Background(), node.Caller{Remote: true, Device: phone}, string(capability.ConfirmAnswer), body); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(8 * time.Second):
		t.Fatal("devices grant wait")
	}
	if waitCode != 0 || !strings.Contains(waitErr, approval.AgentNotice) {
		t.Fatalf("wait: %d %s %s", waitCode, waitOut, waitErr)
	}
	roster, err = capability.LoadRoster(loaded.DevicesPath())
	if err != nil {
		t.Fatal(err)
	}
	if d := roster.Get(dummy.ID); d == nil || !d.Has(capability.Any) {
		t.Fatal("grant did not apply")
	}
}

func addQualifiedPhone(t *testing.T, cfg string) string {
	t.Helper()
	loaded, _, _, err := loadConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	phoneID, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	roster, err := capability.LoadRoster(loaded.DevicesPath())
	if err != nil {
		t.Fatal(err)
	}
	grants := capability.DefaultSet()
	grants[capability.ConfirmAnswer] = true
	grants[capability.ConfirmRead] = true
	phone, err := roster.AddStored("phone", phoneID.Public(), grants, capability.KeyNonExportable, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return phone.ID
}

func TestCLIApprovalUsage(t *testing.T) {
	code, _, errOut := tether(t, "", "approval")
	if code != 2 || !strings.Contains(errOut, "tether approval status") {
		t.Fatalf("usage: %d %s", code, errOut)
	}
}

func TestManagedCLIAction(t *testing.T) {
	if !managedCLIAction("pair.issue", nil) || managedCLIAction("devices.revoke", map[string]any{"id": "x"}) {
		t.Fatal("pair/revoke")
	}
	if !managedCLIAction("devices.grant", map[string]any{"add": []string{"*"}}) {
		t.Fatal("grant add")
	}
	if managedCLIAction("devices.grant", map[string]any{"remove": []string{"*"}}) {
		t.Fatal("grant remove")
	}
	on := true
	off := false
	if managedCLIAction("approval.set", map[string]any{"on": on}) || !managedCLIAction("approval.set", map[string]any{"on": off}) {
		t.Fatal("approval.set")
	}
}

func TestApprovalRefusedNotice(t *testing.T) {
	pe := &protocol.Error{Code: protocol.CodeUnavailable, Message: "no device can approve: pair a phone over the relay first"}
	if !approvalRefused(pe) {
		t.Fatal("no-approver")
	}
}
