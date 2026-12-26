package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const confirmInput = `{"id":"dingduty:a1:1","source":"dingduty","title":"张三-机密标题","summary":"摘要-机密","body":"正文-机密","draft":"草稿-机密","editable":true,` +
	`"choices":[{"id":"redraft","label":"重拟","input":"text"}],"expires_in":600}`

func pairConfirmDevice(t *testing.T, n *Node, grants capability.Set) Caller {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.Add("phone", id.Public(), grants, time.Now()); err != nil {
		t.Fatal(err)
	}
	return Caller{Remote: true, Device: id.ID(), Entry: entryRelay}
}

func withAnswer() capability.Set {
	s := capability.DefaultSet()
	s[capability.ConfirmAnswer] = true
	return s
}

func TestConfirmLocalOnlyAndFlow(t *testing.T) {
	n, logs := newTestNode(t)
	ctx := context.Background()
	phone := pairConfirmDevice(t, n, withAnswer())
	for _, action := range []string{actionConfirmSubmit, actionConfirmGet, actionConfirmWithdraw} {
		if _, err := n.Do(ctx, phone, action, json.RawMessage(`{"id":"x"}`)); !isCode(err, protocol.CodeUnauthorized) {
			t.Fatalf("%s must be local only: %v", action, err)
		}
	}
	sub := n.Hub.Subscribe(16)
	res, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput))
	if err != nil {
		t.Fatal(err)
	}
	if r := res.(confirm.Request); r.State != confirm.Pending || r.Expires-r.Created != 600_000 {
		t.Fatalf("submitted: %+v", r)
	}
	ev := next(t, sub)
	if ev.Type != eventConfirmChanged || strings.Contains(string(ev.Data), "机密") {
		t.Fatalf("event must be content-free: %s %s", ev.Type, ev.Data)
	}
	waited := make(chan confirm.Request, 1)
	go func() {
		res, _ := n.Do(ctx, Caller{}, actionConfirmGet, json.RawMessage(`{"id":"dingduty:a1:1","wait_ms":5000}`))
		waited <- res.(confirm.Request)
	}()
	time.Sleep(50 * time.Millisecond)
	out, err := n.Do(ctx, phone, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"dingduty:a1:1","result":"approve","text":"改过的"}`))
	if err != nil {
		t.Fatal(err)
	}
	if out.(map[string]any)["already"] != false {
		t.Fatalf("first answer: %v", out)
	}
	select {
	case r := <-waited:
		if r.State != confirm.Edited || r.Answer.Text != "改过的" || r.Answer.Device != phone.Device {
			t.Fatalf("waited: %+v", r)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirm.get did not return on settlement")
	}
	ev = next(t, sub)
	var data map[string]any
	_ = json.Unmarshal(ev.Data, &data)
	if data["state"] != confirm.Edited || data["id"] != "dingduty:a1:1" || len(data) != 4 {
		t.Fatalf("settled event: %s", ev.Data)
	}
	out, err = n.Do(ctx, phone, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"dingduty:a1:1","result":"reject"}`))
	if err != nil || out.(map[string]any)["already"] != true {
		t.Fatalf("second answer: %v %v", out, err)
	}
	if strings.Contains(logs.String(), "机密") || strings.Contains(logs.String(), "改过的") {
		t.Fatalf("logs carry content: %s", logs.String())
	}
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(`{"id":"bad id"}`)); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("invalid input: %v", err)
	}
	res, err = n.Do(ctx, Caller{}, actionConfirmWithdraw, json.RawMessage(`{"id":"dingduty:a1:1"}`))
	if err != nil || res.(confirm.Request).State != confirm.Edited {
		t.Fatalf("withdraw of a settled request reports it: %v %v", res, err)
	}
}

func TestConfirmListHidesContentWithoutRead(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput)); err != nil {
		t.Fatal(err)
	}
	reader := pairConfirmDevice(t, n, capability.DefaultSet())
	noRead := capability.DefaultSet()
	delete(noRead, capability.ConfirmRead)
	blind := pairConfirmDevice(t, n, noRead)
	list := func(c Caller) string {
		res, err := n.Do(ctx, c, string(capability.ConfirmList), nil)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(res)
		return string(raw)
	}
	if got := list(reader); !strings.Contains(got, "张三-机密标题") || strings.Contains(got, "正文-机密") {
		t.Fatalf("reader list: %s", got)
	}
	if got := list(blind); strings.Contains(got, "机密") || !strings.Contains(got, `"pending":1`) {
		t.Fatalf("list without confirm.read: %s", got)
	}
}

func TestConfirmPush(t *testing.T) {
	var hits, gone atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/gone") {
			gone.Add(1)
			w.WriteHeader(http.StatusGone)
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cfg := testConfig(t)
	cfg.Push.Enabled = true
	keys, _, err := webpush.Init(cfg.VAPIDPath())
	if err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.cf.push.Client = srv.Client()
	ctx := context.Background()
	reader := pairConfirmDevice(t, n, capability.DefaultSet())
	other := pairConfirmDevice(t, n, capability.DefaultSet())
	res, err := n.Do(ctx, reader, string(capability.PushConfig), nil)
	if err != nil || res.(map[string]any)["public_key"] != keys.Public || res.(map[string]any)["subscribed"] != false {
		t.Fatalf("push.config: %v %v", res, err)
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), keys.Private) {
		t.Fatal("private key leaked")
	}
	if _, err := n.Do(ctx, reader, string(capability.PushSubscribe), json.RawMessage(`{"endpoint":"https://evil.example/x","keys":{"p256dh":"a","auth":"b"}}`)); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("foreign endpoint: %v", err)
	}
	// Subscriptions pointing at the test server, written as the store would.
	p, a := testKeys(t)
	list := []webpush.Subscription{
		{Device: reader.Device, Endpoint: srv.URL + "/ok", P256dh: p, Auth: a},
		{Device: other.Device, Endpoint: srv.URL + "/gone", P256dh: p, Auth: a},
	}
	rawSubs, _ := json.Marshal(list)
	if err := os.WriteFile(cfg.PushSubsPath(), rawSubs, 0o600); err != nil {
		t.Fatal(err)
	}
	subs, err := webpush.OpenSubs(cfg.PushSubsPath())
	if err != nil {
		t.Fatal(err)
	}
	n.cf.subs = subs
	res, err = n.Do(ctx, reader, string(capability.PushConfig), nil)
	if err != nil || res.(map[string]any)["subscribed"] != true {
		t.Fatalf("reader is subscribed: %v %v", res, err)
	}
	none := pairConfirmDevice(t, n, capability.DefaultSet())
	res, err = n.Do(ctx, none, string(capability.PushConfig), nil)
	if err != nil || res.(map[string]any)["subscribed"] != false {
		t.Fatalf("a device with no subscription: %v %v", res, err)
	}
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for (hits.Load() < 1 || gone.Load() < 1) && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hits.Load() != 1 || gone.Load() != 1 {
		t.Fatalf("pushes: ok %d gone %d", hits.Load(), gone.Load())
	}
	for time.Now().Before(deadline) && len(n.cf.subs.All()) != 1 {
		time.Sleep(20 * time.Millisecond)
	}
	if all := n.cf.subs.All(); len(all) != 1 || all[0].Device != reader.Device {
		t.Fatalf("gone subscription removed: %+v", all)
	}
	if _, err := n.Do(ctx, Caller{}, actionDevicesRevoke, json.RawMessage(`{"id":"`+reader.Device+`"}`)); err != nil {
		t.Fatal(err)
	}
	if len(n.cf.subs.All()) != 0 {
		t.Fatal("revoked device keeps its subscription")
	}
	host := endpointHost(srv.URL)
	deadline = time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!strings.Contains(logs.String(), `"msg":"push sent"`) || !strings.Contains(logs.String(), `"msg":"push subscription gone"`)) {
		time.Sleep(20 * time.Millisecond)
	}
	got := logs.String()
	for _, want := range []string{
		`"msg":"push sent"`, `"kind":"confirm"`, `"id":"dingduty:a1:1"`,
		`"device":"` + reader.Device + `"`, `"service":"` + host + `"`, `"status":201`,
		`"msg":"push subscription gone"`, `"device":"` + other.Device + `"`, `"status":410`,
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("log missing %s\n%s", want, got)
		}
	}
	if strings.Contains(got, "/ok") || strings.Contains(got, "/gone") || strings.Contains(got, "机密") {
		t.Fatalf("logs carry endpoints or content: %s", got)
	}
}

func TestConfirmPushNamesTheComputer(t *testing.T) {
	n, _ := newTestNode(t)
	ch := confirm.Change{Added: true, Pending: 2, Request: confirm.Request{ID: "dingduty:a1:1", State: confirm.Pending}}
	raw, err := json.Marshal(n.confirmNotice(ch))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"t":"confirm"`) || !strings.Contains(string(raw), `"nd":"`+n.rem.id.ID()+`"`) || strings.Contains(string(raw), "机密") {
		t.Fatalf("confirm push: %s", raw)
	}
	ch.Added = false
	ch.Request.State = confirm.Expired
	raw, err = json.Marshal(n.confirmNotice(ch))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"t":"settled"`) || !strings.Contains(string(raw), `"s":"expired"`) || !strings.Contains(string(raw), `"nd":"`+n.rem.id.ID()+`"`) {
		t.Fatalf("settled push: %s", raw)
	}
}

func TestPushNotSentIsLoggedOnce(t *testing.T) {
	var tick atomic.Int64
	tick.Store(time.Date(2026, 12, 7, 2, 23, 0, 0, time.UTC).UnixNano())
	now := func() time.Time { return time.Unix(0, tick.Load()).UTC() }
	cfg := testConfig(t)
	cfg.Push.Enabled = true
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil)), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	submit := func(id string) {
		t.Helper()
		in := strings.Replace(confirmInput, "dingduty:a1:1", id, 1)
		if _, err := n.Do(context.Background(), Caller{}, actionConfirmSubmit, json.RawMessage(in)); err != nil {
			t.Fatal(err)
		}
	}
	submit("dingduty:a1:1")
	submit("dingduty:a1:2")
	if got := strings.Count(logs.String(), `"reason":"no VAPID"`); got != 1 {
		t.Fatalf("no VAPID logged %d times:\n%s", got, logs.String())
	}
	if strings.Contains(logs.String(), "机密") {
		t.Fatal(logs.String())
	}
	tick.Add(int64(time.Minute + time.Second))
	submit("dingduty:a1:3")
	if got := strings.Count(logs.String(), `"reason":"no VAPID"`); got != 2 {
		t.Fatalf("after a minute, no VAPID logged %d times:\n%s", got, logs.String())
	}
	n.convPush(webpush.KindDone, hostCursor, "c-1", "")
	n.convPush(webpush.KindDone, hostCursor, "c-2", "")
	if got := strings.Count(logs.String(), `"reason":"no VAPID"`); got != 2 {
		t.Fatalf("conversation pushes share the minute: %d\n%s", got, logs.String())
	}
	tick.Add(int64(time.Minute + time.Second))
	n.convPush(webpush.KindError, hostCursor, "c-3", "")
	if !strings.Contains(logs.String(), `"kind":"error"`) || strings.Count(logs.String(), `"reason":"no VAPID"`) != 3 {
		t.Fatalf("conversation push without keys:\n%s", logs.String())
	}
}

func TestPushSkipsADeviceThatMayNotRead(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cfg := testConfig(t)
	cfg.Push.Enabled = true
	if _, _, err := webpush.Init(cfg.VAPIDPath()); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.cf.push.Client = srv.Client()
	noRead := capability.DefaultSet()
	delete(noRead, capability.ConfirmRead)
	blind := pairConfirmDevice(t, n, noRead)
	p, a := testKeys(t)
	rawSubs, _ := json.Marshal([]webpush.Subscription{{Device: blind.Device, Endpoint: srv.URL + "/secret-path", P256dh: p, Auth: a}})
	if err := os.WriteFile(cfg.PushSubsPath(), rawSubs, 0o600); err != nil {
		t.Fatal(err)
	}
	subs, err := webpush.OpenSubs(cfg.PushSubsPath())
	if err != nil {
		t.Fatal(err)
	}
	n.cf.subs = subs
	if _, err := n.Do(context.Background(), Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !strings.Contains(logs.String(), `"reason":"no target"`) {
		time.Sleep(20 * time.Millisecond)
	}
	got := logs.String()
	for _, want := range []string{`"reason":"no target"`, `"kind":"confirm"`, `"id":"dingduty:a1:1"`, `"targets":1`, `"skipped":1`} {
		if !strings.Contains(got, want) {
			t.Fatalf("log missing %s\n%s", want, got)
		}
	}
	if hits.Load() != 0 || strings.Contains(got, "secret-path") || strings.Contains(got, "机密") || strings.Contains(got, `"msg":"push sent"`) {
		t.Fatalf("a device that may not read was pushed: hits %d\n%s", hits.Load(), got)
	}
}
