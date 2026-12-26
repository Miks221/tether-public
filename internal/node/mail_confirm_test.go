package node

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

// mailSecret marks the content only a qualified device may see.
const mailSecret = "对方自填-机密主题"

const mailRequestID = "mail.n1.0123456789abcdef"

// submitMailRequest makes a tether-mail request the way the node does.
func submitMailRequest(t *testing.T, n *Node) confirm.Request {
	t.Helper()
	r, created, err := n.cf.store.Submit(confirm.Input{
		ID: mailRequestID, Source: sourceMail, Title: "kiro-mac",
		Summary: "grok 发来 1 封", Body: "主题（对方自填）：" + mailSecret,
		Choices: []confirm.Choice{{ID: "wake", Label: "放行并唤醒这一次"}, {ID: "hold", Label: "先不处理"}},
	})
	if err != nil || !created {
		t.Fatalf("submit: %v %v", created, err)
	}
	return r
}

// pairStored pairs a device that said how it keeps its key.
func pairStored(t *testing.T, n *Node, name, storage string, grants capability.Set) Caller {
	t.Helper()
	id, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.AddStored(name, id.Public(), grants, storage, time.Now()); err != nil {
		t.Fatal(err)
	}
	return Caller{Remote: true, Device: id.ID(), Entry: entryRelay}
}

func answerAndRead() capability.Set {
	s := capability.DefaultSet()
	s[capability.ConfirmAnswer] = true
	s[capability.ConfirmRead] = true
	return s
}

func asJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestConfirmViewRedactsEveryRoute(t *testing.T) {
	n, logs := newTestNode(t)
	ctx := context.Background()
	submitMailRequest(t, n)
	noRead := answerAndRead()
	delete(noRead, capability.ConfirmRead)
	callers := map[string]Caller{
		"local":         {},
		"cli device":    pairStored(t, n, "cli", capability.KeyExportable, answerAndRead()),
		"tailnet":       pairStored(t, n, "tailnet", "", answerAndRead()),
		"pwa, no read":  pairStored(t, n, "pwa-noread", capability.KeyNonExportable, noRead),
		"pwa, no grant": pairStored(t, n, "pwa-plain", capability.KeyNonExportable, capability.DefaultSet()),
	}
	qualified := pairStored(t, n, "pwa", capability.KeyNonExportable, answerAndRead())
	// every confirm.* route must be in this test
	handled := map[string]bool{actionConfirmSubmit: true, actionConfirmGet: true, actionConfirmWithdraw: true,
		string(capability.ConfirmList): true, string(capability.ConfirmRead): true, string(capability.ConfirmAnswer): true}
	var routes []string
	for name := range n.routes {
		if strings.HasPrefix(name, "confirm.") {
			routes = append(routes, name)
		}
	}
	sort.Strings(routes)
	for _, r := range routes {
		if !handled[r] {
			t.Fatalf("route %s returns requests too: add it to this test and to confirmView", r)
		}
	}
	id := `{"id":"` + mailRequestID + `"}`
	for who, c := range callers {
		calls := map[string]string{string(capability.ConfirmList): `{}`, string(capability.ConfirmRead): id}
		if !c.Remote {
			calls[actionConfirmGet] = `{"id":"` + mailRequestID + `","wait_ms":0}`
			calls[actionConfirmWithdraw] = id
			calls[actionConfirmSubmit] = `{"id":"` + mailRequestID + `","source":"dingduty","title":"x","summary":"x","body":"x","draft":"x"}`
			calls[string(capability.ConfirmAnswer)] = `{"id":"` + mailRequestID + `","result":"choose","choice":"wake"}`
		} else {
			calls[string(capability.ConfirmAnswer)] = `{"id":"` + mailRequestID + `","result":"choose","choice":"wake"}`
		}
		for action, args := range calls {
			res, err := n.Do(ctx, c, action, json.RawMessage(args))
			out := asJSON(t, res)
			if err != nil {
				out += err.Error()
			}
			if strings.Contains(out, mailSecret) || strings.Contains(out, "grok 发来") {
				t.Fatalf("%s via %s saw the content: %s", who, action, out)
			}
			if action == string(capability.ConfirmRead) && err == nil && !strings.Contains(out, `"title":"kiro-mac"`) {
				t.Fatalf("%s via %s: the limited view keeps the title: %s", who, action, out)
			}
		}
	}
	// nobody above settled or withdrew it
	if r, err := n.cf.store.Get(mailRequestID); err != nil || r.State != confirm.Pending {
		t.Fatalf("the request after the attempts: %+v %v", r, err)
	}
	// the qualified device reads it in full and answers it
	res, err := n.Do(ctx, qualified, string(capability.ConfirmRead), json.RawMessage(id))
	if err != nil || !strings.Contains(asJSON(t, res), mailSecret) {
		t.Fatalf("qualified read: %v %v", asJSON(t, res), err)
	}
	if res, err := n.Do(ctx, qualified, string(capability.ConfirmList), nil); err != nil || !strings.Contains(asJSON(t, res), "grok 发来") {
		t.Fatalf("qualified list: %v %v", asJSON(t, res), err)
	}
	if _, err := n.Do(ctx, qualified, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"`+mailRequestID+`","result":"choose","choice":"hold"}`)); err != nil {
		t.Fatalf("qualified answer: %v", err)
	}
	if r, _ := n.cf.store.Get(mailRequestID); r.State != confirm.Chosen || r.Answer.Device != qualified.Device {
		t.Fatalf("answered: %+v", r)
	}
	if strings.Contains(logs.String(), mailSecret) {
		t.Fatal("the content reached the log")
	}
}

func TestConfirmSubmitCollisionRefused(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	submitMailRequest(t, n)
	_, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(`{"id":"`+mailRequestID+`","source":"dingduty","title":"x","summary":"x","body":"x","draft":"x"}`))
	if !isCode(err, protocol.CodeBadRequest) || strings.Contains(err.Error(), mailSecret) {
		t.Fatalf("a submit meeting a tether-mail id: %v", err)
	}
	// the node's own source is refused to local programs
	_, err = n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(`{"id":"mail.other","source":"tether-mail","title":"x","summary":"x","body":"x","draft":"x"}`))
	if !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("a local submit with source tether-mail: %v", err)
	}
	if _, err := n.cf.store.Get("mail.other"); err == nil {
		t.Fatal("the refused request was stored")
	}
}

func TestConfirmWithdrawTetherMailRefused(t *testing.T) {
	n, _ := newTestNode(t)
	submitMailRequest(t, n)
	res, err := n.Do(context.Background(), Caller{}, actionConfirmWithdraw, json.RawMessage(`{"id":"`+mailRequestID+`"}`))
	if !isCode(err, protocol.CodeBadRequest) || strings.Contains(asJSON(t, res)+err.Error(), mailSecret) {
		t.Fatalf("a local withdraw of a tether-mail request: %v %v", res, err)
	}
	if r, _ := n.cf.store.Get(mailRequestID); r.State != confirm.Pending {
		t.Fatalf("withdrawn after all: %+v", r)
	}
}

func TestMailConfirmRefusesLocalAndCLIAnswers(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	submitMailRequest(t, n)
	noRead := answerAndRead()
	delete(noRead, capability.ConfirmRead)
	for who, c := range map[string]Caller{
		"local":        {},
		"cli device":   pairStored(t, n, "cli", capability.KeyExportable, answerAndRead()),
		"tailnet":      pairStored(t, n, "tailnet", "", answerAndRead()),
		"pwa, no read": pairStored(t, n, "pwa-noread", capability.KeyNonExportable, noRead),
	} {
		_, err := n.Do(ctx, c, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"`+mailRequestID+`","result":"choose","choice":"wake"}`))
		if !isCode(err, protocol.CodeUnauthorized) {
			t.Fatalf("%s answered a tether-mail request: %v", who, err)
		}
	}
	if r, _ := n.cf.store.Get(mailRequestID); r.State != confirm.Pending {
		t.Fatalf("settled by a refused answer: %+v", r)
	}
	// other requests are answered locally as before
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Do(ctx, Caller{}, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"dingduty:a1:1","result":"reject"}`)); err != nil {
		t.Fatalf("a local answer to another source: %v", err)
	}
}

// TestConfirmPushStillSent: a tether-mail request is pushed like any other
// (the push names only its id), besides reaching the mail client.
func TestConfirmPushStillSent(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer srv.Close()
	cfg := testConfig(t)
	cfg.Push.Enabled = true
	if _, _, err := webpush.Init(cfg.VAPIDPath()); err != nil {
		t.Fatal(err)
	}
	n, err := New(cfg, Options{Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	n.cf.push.Client = srv.Client()
	dev := pairConfirmDevice(t, n, capability.DefaultSet())
	p, a := testKeys(t)
	raw, _ := json.Marshal([]webpush.Subscription{{Device: dev.Device, Endpoint: srv.URL + "/ok", P256dh: p, Auth: a}})
	if err := os.WriteFile(cfg.PushSubsPath(), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	subs, err := webpush.OpenSubs(cfg.PushSubsPath())
	if err != nil {
		t.Fatal(err)
	}
	n.cf.subs = subs
	var told atomic.Int32
	n.cf.mailChanged = func(string) { told.Add(1) }
	submitMailRequest(t, n)
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() < 1 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hits.Load() != 1 || told.Load() != 1 {
		t.Fatalf("pushes %d, the mail client told %d times", hits.Load(), told.Load())
	}
}

func TestConfirmMailChangesReachTheMailClient(t *testing.T) {
	n, _ := newTestNode(t)
	var mu sync.Mutex
	var got []string
	n.cf.mailChanged = func(id string) {
		mu.Lock()
		got = append(got, id)
		mu.Unlock()
	}
	submitMailRequest(t, n)
	if _, err := n.Do(context.Background(), Caller{}, actionConfirmSubmit, json.RawMessage(confirmInput)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.cf.store.Withdraw(mailRequestID); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != mailRequestID || got[1] != mailRequestID {
		t.Fatalf("the mail client was told: %q", got)
	}
}
