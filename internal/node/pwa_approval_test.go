//go:build uicheck

package node

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	appr "github.com/Miks221/tether-public/internal/approval"
	"github.com/Miks221/tether-public/internal/capability"
)

// TestPWAApproval: with the switch on, pair.issue waits; a tailnet-paired
// page that keeps a non-exportable key shows 「要你批准的改动」 and 批准
// runs the original action. Every text is made up.
func TestPWAApproval(t *testing.T) {
	exe := findBrowser(t)
	n, _ := startBridgeNodeLogs(t)
	n.SetCursor(&fakeCursor{running: true, pid: 4242})
	n.SetHistory(newUIHistory())
	srv := httptest.NewServer(n.rem)
	t.Cleanup(srv.Close)
	p := launchBrowser(t, exe).openPage(t)
	p.viewport(390, 844)
	p.navigate(srv.URL + "/")
	p.until("pairing page", `document.querySelector("#view h1")?.textContent === "配对这台设备"`, uiWait)
	res, err := call(t, n, "pair.issue", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	p.fill("code", "#code", res.(map[string]any)["code"].(string))
	p.click("pair", "#view button[type=submit]", "配对")
	p.until("list", `location.hash === "#/"`, uiWait)

	markNonExportable(t, n)
	device := n.rem.roster.List()[0].ID
	if _, err := n.rem.roster.SetGrants(device, []capability.Action{capability.ConfirmAnswer, capability.ConfirmRead}, nil); err != nil {
		t.Fatal(err)
	}
	if d := n.rem.roster.Get(device); d == nil || d.KeyStorage != capability.KeyNonExportable || !n.hasQualifiedDevice() {
		t.Fatalf("not qualified: %+v", d)
	}
	if _, err := call(t, n, actionApprovalSet, `{"on":true}`); err != nil {
		t.Fatal(err)
	}

	res, err = call(t, n, actionPairIssue, `{}`)
	id := pendingID(t, res, err)
	card := `[...document.querySelectorAll("#attention .card")].some((c) => (c.textContent || "").includes("要你批准的改动") && (c.textContent || "").includes("批准"))`
	p.until("auth card", card, uiWait)
	p.screenshot(filepath.Join(screenshotDir(t), "approval-auth-card.png"), 390, 844)
	p.click("approve", "#attention button.primary", "批准")
	p.until("card gone", `!(`+card+`)`, uiWait)
	got, err := n.ap.store.Get(id)
	if err != nil || got.State != appr.Approved || !strings.Contains(string(got.Result), `"code"`) {
		t.Fatalf("replay: %+v %v", got, err)
	}
}

func markNonExportable(t *testing.T, n *Node) {
	t.Helper()
	path := n.cfg.DevicesPath()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list []capability.Device
	if err := json.Unmarshal(raw, &list); err != nil || len(list) == 0 {
		t.Fatalf("devices.json: %v %s", err, raw)
	}
	for i := range list {
		list[i].KeyStorage = capability.KeyNonExportable
	}
	out, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if d := n.rem.roster.Get(list[0].ID); d == nil || d.KeyStorage != capability.KeyNonExportable {
		t.Fatalf("roster did not take key_storage: %+v", d)
	}
}
