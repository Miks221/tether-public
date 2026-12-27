package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

const openReport = `{"kind":"open","shell":{"process":-1800,"view":-900,"load":-700,"loads":1,"terminated":0,"reason":"open"},` +
	`"nav":{"type":"navigate","sw":true,"ttfb":16,"dom":37},"t":{"shown":59,"online":562,"list":707}}`

// A report is kept with the device's name and entry, listed newest first,
// and logged as numbers.
func TestClientMetricsKeptAndListed(t *testing.T) {
	n, logs := newTestNode(t)
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.Add("my phone", id.Public(), capability.DefaultSet(), time.Now()); err != nil {
		t.Fatal(err)
	}
	phone := Caller{Remote: true, Device: id.ID(), Entry: entryRelay}
	if _, err := n.Do(context.Background(), phone, "client.metrics", json.RawMessage(openReport)); err != nil {
		t.Fatalf("open: %v", err)
	}
	resume := `{"kind":"resume","hidden":600000,"t":{"online":420,"list":560}}`
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: id.ID(), Entry: entryTailnet}, "client.metrics", json.RawMessage(resume)); err != nil {
		t.Fatalf("resume: %v", err)
	}
	if _, err := n.Do(context.Background(), phone, actionLoadsList, nil); !isCode(err, protocol.CodeUnauthorized) {
		t.Fatalf("loads.list must stay local-only, got %v", err)
	}
	res, err := n.Do(context.Background(), Caller{}, actionLoadsList, nil)
	if err != nil {
		t.Fatal(err)
	}
	list := res.([]pageLoad)
	if len(list) != 2 || list[0].Kind != "resume" || list[0].Entry != entryTailnet || list[1].Kind != "open" || list[1].Entry != entryRelay {
		t.Fatalf("list: %+v", list)
	}
	if list[1].Name != "my phone" || list[1].Device != id.ID() || list[1].At == 0 || list[1].Shell == nil || *list[1].Shell.Process != -1800 || !list[1].Nav.SW || *list[1].T.List != 707 {
		t.Fatalf("open kept wrong: %+v", list[1])
	}
	if list[0].Hidden == nil || *list[0].Hidden != 600000 || list[0].Shell != nil || list[0].Nav != nil || *list[0].T.Online != 420 {
		t.Fatalf("resume kept wrong: %+v", list[0])
	}
	raw, _ := json.Marshal(list[1])
	for _, want := range []string{`"shell":{"process":-1800`, `"nav":{"type":"navigate","sw":true`, `"t":{"shown":59,"online":562,"list":707}`, `"name":"my phone"`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("json lacks %s: %s", want, raw)
		}
	}
	out := logs.String()
	for _, want := range []string{`"msg":"page load"`, `"shell_ms":1800`, `"launch_ms":900`, `"webkit_ms":700`, `"online_ms":562`, `"list_ms":707`, `"sw":true`, `"kind":"resume"`, `"hidden_ms":600000`} {
		if !strings.Contains(out, want) {
			t.Fatalf("log lacks %s:\n%s", want, out)
		}
	}
	// limit, and the cap on what is kept
	for i := 0; i < pageLoads+5; i++ {
		if _, err := n.Do(context.Background(), phone, "client.metrics", json.RawMessage(fmt.Sprintf(`{"kind":"open","t":{"online":%d}}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	res, _ = n.Do(context.Background(), Caller{}, actionLoadsList, json.RawMessage(`{"limit":3}`))
	if list = res.([]pageLoad); len(list) != 3 || *list[0].T.Online != pageLoads+4 || *list[2].T.Online != pageLoads+2 {
		t.Fatalf("limit 3: %+v", list)
	}
	res, _ = n.Do(context.Background(), Caller{}, actionLoadsList, nil)
	if list = res.([]pageLoad); len(list) != pageLoads || list[len(list)-1].Kind != "open" || list[len(list)-1].T.Online == nil || *list[len(list)-1].T.Online != 5 {
		t.Fatalf("cap: %d kept, oldest %+v", len(list), list[len(list)-1])
	}
}

func isCode(err error, code string) bool {
	var pe *protocol.Error
	return errors.As(err, &pe) && pe.Code == code
}

// Anything outside the word lists or the ranges is a bad_request and is
// not kept.
func TestClientMetricsRefusesBadReports(t *testing.T) {
	n, _ := newTestNode(t)
	bad := []string{
		`{"kind":"load","t":{}}`,
		`{"kind":"open","hidden":5,"t":{}}`,
		`{"kind":"resume","nav":{"type":"navigate"},"t":{}}`,
		`{"kind":"resume","shell":{"loads":1},"t":{}}`,
		`{"kind":"open","shell":{"reason":"crash"},"t":{}}`,
		`{"kind":"open","shell":{"loads":-1},"t":{}}`,
		`{"kind":"open","shell":{"terminated":10001},"t":{}}`,
		`{"kind":"open","nav":{"type":"magic"},"t":{}}`,
		`{"kind":"open","why":"crash","t":{}}`,
		`{"kind":"open","prev":"crash","t":{}}`,
		`{"kind":"open","prev":"killed","t":{}}`,
		`{"kind":"open","prev":"killed","prev_vis":"x","prev_gap":1,"prev_age":1,"t":{}}`,
		`{"kind":"open","prev_vis":"v","t":{}}`,
		`{"kind":"resume","prev":"killed","prev_vis":"v","prev_gap":1,"prev_age":1,"t":{}}`,
		`{"kind":"open","prev":"killed","prev_vis":"v","prev_gap":86400001,"prev_age":1,"t":{}}`,
		`{"kind":"open","t":{"online":86400001}}`,
		`{"kind":"open","shell":{"process":-86400001},"t":{}}`,
		`{"kind":"open","t":{"online":"562"}}`,
		`[]`,
		`{"kind":"open","t":{},"pad":"` + strings.Repeat("x", maxMetricsArgs) + `"}`,
	}
	for _, args := range bad {
		if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_AAAAAAAAAAAAAAAAAAAAAAAA", Entry: entryRelay}, "client.metrics", json.RawMessage(args)); !isCode(err, protocol.CodeBadRequest) {
			t.Fatalf("%.80s: want bad_request, got %v", args, err)
		}
	}
	res, _ := n.Do(context.Background(), Caller{}, actionLoadsList, nil)
	if len(res.([]pageLoad)) != 0 {
		t.Fatal("a refused report was kept")
	}
	// the smallest valid report
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_AAAAAAAAAAAAAAAAAAAAAAAA"}, "client.metrics", json.RawMessage(`{"kind":"open"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_AAAAAAAAAAAAAAAAAAAAAAAA"}, "client.metrics", json.RawMessage(`{"kind":"open","why":"blank","t":{"recover":80}}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev_AAAAAAAAAAAAAAAAAAAAAAAA"}, "client.metrics", json.RawMessage(`{"kind":"open","why":"history","prev":"killed","prev_vis":"h","prev_gap":4000,"prev_age":120000,"t":{}}`)); err != nil {
		t.Fatal(err)
	}
	res, _ = n.Do(context.Background(), Caller{}, actionLoadsList, nil)
	if list := res.([]pageLoad); len(list) != 3 || list[0].Prev != "killed" || list[0].PrevVis != "h" || list[0].PrevGap == nil || *list[0].PrevGap != 4000 || list[0].PrevAge == nil || *list[0].PrevAge != 120000 || list[0].Why != "history" || list[1].Why != "blank" || list[1].T.Recover == nil || *list[1].T.Recover != 80 || list[2].Entry != "local" || list[2].Name != "" {
		t.Fatalf("minimal: %+v", list)
	}
}

func TestPageFaultValidation(tester *testing.T) {
	server, logs := newTestNode(tester)
	caller := Caller{Remote: true, Device: "dev_AAAAAAAAAAAAAAAAAAAAAAAA", Entry: entryRelay}
	const fault = `{"event":"view-blank","page":"conversation","build":"a12345bcde","at":1700000000000,"pwa":true,"bubbles":14,"images":2,"source":"app","line":321}`
	report := func(body string) error {
		_, err := server.Do(context.Background(), caller, "client.metrics", json.RawMessage(`{"kind":"diagnostic","diagnostics":[`+body+`]}`))
		return err
	}
	for _, invalid := range []string{
		"", strings.Repeat(fault+",", 4) + fault,
		strings.Replace(fault, "view-blank", "private-message", 1),
		strings.Replace(fault, "conversation", "private-route", 1),
		strings.Replace(fault, "a12345bcde", "private-value", 1),
		strings.Replace(fault, "app", "private-url", 1),
		strings.Replace(fault, "321", "-1", 1),
	} {
		if !isCode(report(invalid), protocol.CodeBadRequest) {
			tester.Fatal("accepted malformed diagnostics")
		}
	}
	if err := report(fault); err != nil {
		tester.Fatal(err)
	}
	if len(server.loads) != 1 || !strings.Contains(logs.String(), "view-blank") || strings.Contains(logs.String(), "private-") {
		tester.Fatal("expected only the validated event in the log")
	}
}

// client.metrics is granted by default; loads.list never is.
func TestClientMetricsIsADefaultGrant(t *testing.T) {
	if !capability.DefaultSet()[capability.ClientMetrics] {
		t.Fatal("client.metrics must be on by default")
	}
	if capability.Known(capability.Action(actionLoadsList)) {
		t.Fatal("loads.list must not be a grantable action")
	}
}
