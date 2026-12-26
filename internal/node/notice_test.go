package node

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/notice"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

func TestNoticeFlow(t *testing.T) {
	n, logs := newTestNode(t)
	ctx := context.Background()
	phone := pairConfirmDevice(t, n, capability.DefaultSet())
	if _, err := n.Do(ctx, phone, actionNoticeSubmit, json.RawMessage(`{"source":"talos","title":"t"}`)); !isCode(err, protocol.CodeUnauthorized) {
		t.Fatalf("remote submit: %v", err)
	}
	blindGrants := capability.DefaultSet()
	delete(blindGrants, capability.NoticeRead)
	blind := pairConfirmDevice(t, n, blindGrants)

	sub := n.Hub.Subscribe(16)
	res, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"id":"nt_flow","source":"talos","title":"机密标题","body":"机密正文"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["id"] != "nt_flow" || res.(map[string]any)["created"] != true {
		t.Fatalf("submit: %v", res)
	}
	ev := next(t, sub)
	var data map[string]any
	if ev.Type != eventNoticeChanged || json.Unmarshal(ev.Data, &data) != nil || len(data) != 4 ||
		data["id"] != "nt_flow" || data["source"] != "talos" || data["state"] != notice.Unread || data["unread"] != float64(1) ||
		strings.Contains(string(ev.Data), "机密") {
		t.Fatalf("event: %s %s", ev.Type, ev.Data)
	}
	again, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"id":"nt_flow","source":"talos","title":"other"}`))
	if err != nil || again.(map[string]any)["created"] != false {
		t.Fatalf("same id: %v %v", again, err)
	}
	noEvent(t, sub)

	listRaw, err := n.Do(ctx, phone, string(capability.NoticeList), nil)
	if err != nil {
		t.Fatal(err)
	}
	listed, _ := json.Marshal(listRaw)
	if !strings.Contains(string(listed), `"title":"机密标题"`) || strings.Contains(string(listed), "机密正文") || !strings.Contains(string(listed), `"unread":1`) {
		t.Fatalf("reader list: %s", listed)
	}
	blindRaw, err := n.Do(ctx, blind, string(capability.NoticeList), nil)
	if err != nil {
		t.Fatal(err)
	}
	hidden, _ := json.Marshal(blindRaw)
	if strings.Contains(string(hidden), `"title"`) || strings.Contains(string(hidden), "机密") {
		t.Fatalf("list without notice.read: %s", hidden)
	}

	read, err := n.Do(ctx, phone, string(capability.NoticeRead), json.RawMessage(`{"id":"nt_flow"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := read.(notice.Notice)
	if got.Body != "机密正文" || got.State != notice.Read || got.Title != "机密标题" {
		t.Fatalf("read: %+v", got)
	}
	ev = next(t, sub)
	data = nil
	if ev.Type != eventNoticeChanged || json.Unmarshal(ev.Data, &data) != nil || data["state"] != notice.Read || data["unread"] != float64(0) || strings.Contains(string(ev.Data), "机密") {
		t.Fatalf("read event: %s %s", ev.Type, ev.Data)
	}
	if _, err := n.Do(ctx, phone, string(capability.NoticeRead), json.RawMessage(`{"id":"nt_flow"}`)); err != nil {
		t.Fatal(err)
	}
	noEvent(t, sub)
	if _, err := n.Do(ctx, Caller{}, string(capability.NoticeRead), json.RawMessage(`{"id":"missing"}`)); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("missing: %v", err)
	}
	big := `{"source":"talos","title":"t","body":"` + strings.Repeat("x", maxNoticeArgs) + `"}`
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(big)); !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("oversize: %v", err)
	}
	full, _ := json.Marshal(map[string]string{"source": "talos", "title": "t", "body": strings.Repeat("<", 40<<10)})
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(full)); err != nil {
		t.Fatalf("a 40 KiB body that JSON escapes: %v", err)
	}
	if strings.Contains(logs.String(), "机密") || strings.Contains(logs.String(), strings.Repeat("x", 80)) {
		t.Fatalf("logs carry content: %s", logs.String())
	}
	if _, err := os.Stat(n.cfg.NoticesPath()); err != nil {
		t.Fatal(err)
	}
}

// notice.submit is the loopback call. It cannot name a conversation, even
// when the JSON carries host and conversation.
func TestNoticeSubmitIgnoresConversation(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	res, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"id":"nt_loop","source":"talos","title":"t","host":"codex","conversation":"c1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.(map[string]any)["id"] != "nt_loop" {
		t.Fatalf("submit: %v", res)
	}
	read, err := n.Do(ctx, Caller{}, string(capability.NoticeRead), json.RawMessage(`{"id":"nt_loop"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := read.(notice.Notice)
	if got.Host != "" || got.Conversation != "" || got.Title != "t" {
		t.Fatalf("loopback set the conversation: %+v", got)
	}
}

func TestNoticeDoesNotCountAsConfirm(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	if n.cf.store.Pending() != 0 {
		t.Fatal(n.cf.store.Pending())
	}
	one := func(id string) json.RawMessage {
		return json.RawMessage(strings.Replace(confirmInput, "dingduty:a1:1", id, 1))
	}
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, one("dingduty:a1:1")); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"source":"talos","title":"t"}`)); err != nil {
		t.Fatal(err)
	}
	if n.cf.store.Pending() != 1 {
		t.Fatalf("pending %d", n.cf.store.Pending())
	}
	for i := 2; i <= confirm.MaxPending; i++ {
		if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, one(fmt.Sprintf("dingduty:a1:%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if n.cf.store.Pending() != confirm.MaxPending {
		t.Fatalf("full pending %d", n.cf.store.Pending())
	}
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"source":"talos","title":"still"}`)); err != nil {
		t.Fatalf("notice while confirms are full: %v", err)
	}
	if n.cf.store.Pending() != confirm.MaxPending {
		t.Fatalf("pending changed to %d", n.cf.store.Pending())
	}
	if _, err := n.Do(ctx, Caller{}, actionConfirmSubmit, one("dingduty:a1:full")); !isCode(err, protocol.CodeUnavailable) {
		t.Fatalf("51st confirm: %v", err)
	}
}

func TestNoticePushPayload(t *testing.T) {
	n, _ := newTestNode(t)
	nt := notice.Notice{ID: "nt_shape", Source: "talos", Title: "第一行\n第二行" + strings.Repeat("名", 80)}
	raw, err := json.Marshal(n.noticePush(nt))
	if err != nil {
		t.Fatal(err)
	}
	var keys map[string]json.RawMessage
	if json.Unmarshal(raw, &keys) != nil || len(keys) != 6 {
		t.Fatalf("keys: %s", raw)
	}
	for _, k := range []string{"t", "id", "ti", "src", "pc", "nd"} {
		if _, ok := keys[k]; !ok {
			t.Fatalf("missing %s in %s", k, raw)
		}
	}
	if !strings.HasPrefix(string(raw), `{"t":"notice","id":"nt_shape","ti":`) || !strings.Contains(string(raw), `"src":"talos"`) {
		t.Fatalf("order: %s", raw)
	}
	var got webpush.Message
	if json.Unmarshal(raw, &got) != nil || got.Title != clipTitle(nt.Title) || strings.Contains(got.Title, "\n") ||
		got.Computer != n.cfg.Relay.DisplayName() || got.Node != n.rem.id.ID() || got.Source != "talos" || got.ID != nt.ID {
		t.Fatalf("payload: %s", raw)
	}
}

func TestNoticePush(t *testing.T) {
	var readerHits, mutedHits, blindHits, inheritHits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/reader"):
			readerHits.Add(1)
		case strings.HasSuffix(r.URL.Path, "/muted"):
			mutedHits.Add(1)
		case strings.HasSuffix(r.URL.Path, "/blind"):
			blindHits.Add(1)
		case strings.HasSuffix(r.URL.Path, "/inherit"):
			inheritHits.Add(1)
		}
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
	ctx := context.Background()
	reader := pairConfirmDevice(t, n, capability.DefaultSet())
	muted := pairConfirmDevice(t, n, capability.DefaultSet())
	blindGrants := capability.DefaultSet()
	delete(blindGrants, capability.NoticeRead)
	blind := pairConfirmDevice(t, n, blindGrants)
	inh, err := identity.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := n.rem.roster.AddInheriting("inherited", inh.Public(), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if !n.deviceHas(inh.ID(), capability.NoticeRead) || n.deviceHas(blind.Device, capability.NoticeRead) {
		t.Fatal("grant setup")
	}
	p, a := testKeys(t)
	list := []webpush.Subscription{
		{Device: reader.Device, Endpoint: srv.URL + "/reader", P256dh: p, Auth: a},
		{Device: muted.Device, Endpoint: srv.URL + "/muted", P256dh: p, Auth: a, Mute: []string{webpush.KindNotice}},
		{Device: blind.Device, Endpoint: srv.URL + "/blind", P256dh: p, Auth: a},
		{Device: inh.ID(), Endpoint: srv.URL + "/inherit", P256dh: p, Auth: a},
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
	if n.cf.store.Pending() != 0 {
		t.Fatal(n.cf.store.Pending())
	}
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"id":"nt_push","source":"talos","title":"机密标题"}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (readerHits.Load() < 1 || inheritHits.Load() < 1) {
		time.Sleep(20 * time.Millisecond)
	}
	if readerHits.Load() != 1 || inheritHits.Load() != 1 || mutedHits.Load() != 0 || blindHits.Load() != 0 {
		t.Fatalf("pushes reader %d inherit %d muted %d blind %d", readerHits.Load(), inheritHits.Load(), mutedHits.Load(), blindHits.Load())
	}
	if _, err := n.Do(ctx, Caller{}, actionNoticeSubmit, json.RawMessage(`{"id":"nt_push","source":"talos","title":"机密标题"}`)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Do(ctx, reader, string(capability.NoticeRead), json.RawMessage(`{"id":"nt_push"}`)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond)
	if readerHits.Load() != 1 || inheritHits.Load() != 1 || mutedHits.Load() != 0 || blindHits.Load() != 0 {
		t.Fatalf("extra pushes reader %d inherit %d muted %d blind %d", readerHits.Load(), inheritHits.Load(), mutedHits.Load(), blindHits.Load())
	}
	if n.cf.store.Pending() != 0 {
		t.Fatalf("pending %d", n.cf.store.Pending())
	}
	got := logs.String()
	if !strings.Contains(got, `"kind":"notice"`) || !strings.Contains(got, `"id":"nt_push"`) || strings.Contains(got, "机密标题") {
		t.Fatalf("push log: %s", got)
	}
}

func TestSubMuteIgnoresUnknownKinds(t *testing.T) {
	if got := strings.Join(subMute(acctpool.Ext{extMute: json.RawMessage(`["done","later-kind"]`)}), ","); got != "done" {
		t.Fatalf("unknown kind: %q", got)
	}
	if got := strings.Join(subMute(acctpool.Ext{extMute: json.RawMessage(`["notice","done","notice","ask"]`)}), ","); got != "done,ask,notice" {
		t.Fatalf("reorder: %q", got)
	}
	if subMute(acctpool.Ext{extMute: json.RawMessage(`{"no":1}`)}) != nil {
		t.Fatal("broken JSON was kept")
	}
}
