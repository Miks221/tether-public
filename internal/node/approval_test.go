package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	appr "github.com/Miks221/tether-public/internal/approval"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/confirm"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

func turnOnApproval(t *testing.T, n *Node) Caller {
	t.Helper()
	phone := pairStored(t, n, "owner-phone", capability.KeyNonExportable, answerAndRead())
	if _, err := call(t, n, actionApprovalSet, `{"on":true}`); err != nil {
		t.Fatal(err)
	}
	return phone
}

func pendingCall(t *testing.T, n *Node, action, args string) string {
	t.Helper()
	res, err := call(t, n, action, args)
	return pendingID(t, res, err)
}

func pendingID(t *testing.T, res any, err error) string {
	t.Helper()
	if err != nil {
		t.Fatalf("pending: %v", err)
	}
	raw, _ := json.Marshal(res)
	var p struct {
		ID      string `json:"pending_approval"`
		Expires int64  `json:"expires"`
		Text    string `json:"summary_text"`
		Confirm string `json:"confirm_id"`
	}
	if json.Unmarshal(raw, &p) != nil || p.ID == "" || p.Expires == 0 || p.Text == "" || !strings.HasPrefix(p.Confirm, "auth.") {
		t.Fatalf("pending shape: %s", raw)
	}
	if p.Expires < time.Now().Add(4*time.Minute).UnixMilli() {
		t.Fatalf("expires too soon: %d", p.Expires)
	}
	return p.ID
}

func approveAuth(t *testing.T, n *Node, phone Caller, id string) appr.Record {
	t.Helper()
	rec, err := n.ap.store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := json.Marshal(map[string]any{"id": rec.ConfirmID, "result": confirm.ResultApprove})
	if _, err := n.Do(context.Background(), phone, string(capability.ConfirmAnswer), body); err != nil {
		t.Fatal(err)
	}
	got, err := n.ap.store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func noticeOf(res any) string {
	raw, _ := json.Marshal(res)
	var m struct {
		Notice string `json:"approval_notice"`
	}
	_ = json.Unmarshal(raw, &m)
	return m.Notice
}

func TestOffDoesNotHold(t *testing.T) {
	n, _ := newTestNode(t)
	res, err := call(t, n, actionPairIssue, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"code"`) || strings.Contains(string(raw), "pending_approval") {
		t.Fatalf("default no phone: %s", raw)
	}
	if noticeOf(res) != appr.NoticeNoPhone {
		t.Fatalf("notice: %s", raw)
	}
	st, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	s := st.(CursorStatus)
	if s.Approval.Setting != "default" || s.Approval.Effective || s.Approval.On || s.Approval.Qualified != 0 || s.Approval.Pending != 0 {
		t.Fatalf("status: %+v", s.Approval)
	}
}

func TestApprovalDefaultAndOffRules(t *testing.T) {
	n, _ := newTestNode(t)

	res, err := call(t, n, actionPairIssue, `{}`)
	if err != nil || noticeOf(res) != appr.NoticeNoPhone {
		t.Fatalf("default without phone: %v %v", res, err)
	}

	onRes, err := call(t, n, actionApprovalSet, `{"on":true}`)
	if err != nil || noticeOf(onRes) != appr.NoticeNoPhone {
		t.Fatalf("explicit on without phone: %v %v", onRes, err)
	}
	res, err = call(t, n, actionPairIssue, `{}`)
	if err != nil || noticeOf(res) != appr.NoticeNoPhone || strings.Contains(fmtJSON(res), "pending_approval") {
		t.Fatalf("on without phone still runs: %v %v", res, err)
	}

	if _, err := call(t, n, actionApprovalSet, `{"on":false}`); err != nil {
		t.Fatal(err)
	}
	res, err = call(t, n, actionPairIssue, `{}`)
	if err != nil || noticeOf(res) != "" {
		t.Fatalf("explicit off without phone: %v %v", res, err)
	}

	phone := pairStored(t, n, "owner-phone", capability.KeyNonExportable, answerAndRead())
	st, err := call(t, n, actionApprovalStatus, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(st)
	var view ApprovalStatus
	if json.Unmarshal(raw, &view) != nil || view.Setting != "off" || view.Effective || view.Qualified != 1 {
		t.Fatalf("off with phone: %s", raw)
	}
	res, err = call(t, n, actionPairIssue, `{}`)
	if err != nil || strings.Contains(fmtJSON(res), "pending_approval") {
		t.Fatalf("explicit off does not gate: %v %v", res, err)
	}

	if err := os.Remove(n.cfg.ApprovalSwitchPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	n.ap.mu.Lock()
	n.ap.mode = appr.ModeDefault
	n.ap.mu.Unlock()
	id := pendingCall(t, n, actionPairIssue, `{}`)
	if id == "" {
		t.Fatal("default with phone should hold")
	}
	st, err = call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	s := st.(CursorStatus)
	if s.Approval.Setting != "default" || !s.Approval.Effective || s.Approval.Qualified != 1 {
		t.Fatalf("default with phone: %+v", s.Approval)
	}
	approveAuth(t, n, phone, id)

	offID := pendingCall(t, n, actionApprovalSet, `{"on":false}`)
	if rec := approveAuth(t, n, phone, offID); rec.State != appr.Approved || rec.ErrorCode != "" {
		t.Fatalf("off with phone: %+v", rec)
	}
	if n.ap.modeLocked() != appr.ModeOff {
		t.Fatal("switch still not off")
	}

	if err := os.Remove(n.cfg.ApprovalSwitchPath()); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	n.ap.mu.Lock()
	n.ap.mode = appr.ModeDefault
	n.ap.mu.Unlock()
	if _, err := call(t, n, actionDevicesRevoke, `{"id":"`+phone.Device+`","here":true}`); err != nil {
		t.Fatal(err)
	}
	st, err = call(t, n, actionApprovalStatus, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(st)
	if json.Unmarshal(raw, &view) != nil || view.Qualified != 0 || view.Effective {
		t.Fatalf("revoked device still counted: %s", raw)
	}
	res, err = call(t, n, actionPairIssue, `{}`)
	if err != nil || noticeOf(res) != appr.NoticeNoPhone {
		t.Fatalf("after revoke: %v %v", res, err)
	}
}

func fmtJSON(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

func TestManagedActionsPendingThenRun(t *testing.T) {
	n, logs := newTestNode(t)
	stubShareRelay(n)
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: "alpha", Status: "completed"}},
		bubbles: uaBubbles(4),
	})
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	dummy := pairStored(t, n, "dummy", "", capability.DefaultSet())
	inherit := pairStored(t, n, "inherit-me", "", capability.DefaultSet())
	regSet := capability.DefaultSet()
	regSet[capability.PasskeyRegister] = true
	registrar := pairStored(t, n, "registrar", capability.KeyExportable, regSet)
	shareSet := capability.DefaultSet()
	shareSet[capability.ShareCreate] = true
	sharer := pairStored(t, n, "sharer", "", shareSet)
	phone := turnOnApproval(t, n)
	pk := newTestPasskey(t)
	pk2 := newTestPasskey(t)

	type step struct {
		name   string
		action string
		args   string
		caller Caller
		check  func(*testing.T, appr.Record)
	}
	for _, tc := range []step{
		{"execution.set", "execution.set", `{"host":"codex","mode":"full","confirm":true}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || n.executionMode(hostCodex) != "full" || rec.Summary["host"] != "codex" || rec.Summary["mode"] != "full" {
				t.Fatal("execution policy did not match approval")
			}
		}},
		{"pair.issue", actionPairIssue, `{}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || !strings.Contains(string(rec.Result), `"code"`) {
				t.Fatalf("pair: %+v %s", rec, rec.Result)
			}
		}},
		{"devices.grant", actionDevicesGrant, `{"id":"` + dummy.Device + `","add":["*"]}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" {
				t.Fatalf("grant: %+v", rec)
			}
			if d := n.rem.roster.Get(dummy.Device); d == nil || !d.Has(capability.Any) {
				t.Fatal("grant did not apply")
			}
		}},
		{"devices.inherit", actionDevicesInherit, `{"id":"` + inherit.Device + `"}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" {
				t.Fatalf("inherit: %+v", rec)
			}
			if d := n.rem.roster.Get(inherit.Device); d == nil || !d.Inherit {
				t.Fatal("inherit did not apply")
			}
		}},
		{"grants.set add", actionGrantsSet, `{"add":["conversation.send"]}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" {
				t.Fatalf("grants.set: %+v", rec)
			}
		}},
		{"share.create", "share.create", `{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`, sharer, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || !strings.Contains(string(rec.Result), `"id"`) {
				t.Fatalf("share.create: %+v %s", rec, rec.Result)
			}
		}},
		{"passkey.register", string(capability.PasskeyRegister), `{"id":"` + pk.id + `","key":"` + pk.spk + `","name":"1Password"}`, registrar, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || n.pk.Len() < 1 {
				t.Fatalf("register: %+v len %d", rec, n.pk.Len())
			}
		}},
		{"passkey.add", actionPasskeyAdd, `{"line":` + jsonQuote(pk2.id+"\t"+pk2.spk+"\tother") + `}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || n.pk.Len() < 2 {
				t.Fatalf("add: %+v len %d", rec, n.pk.Len())
			}
		}},
		{"account.key", actionAccountKey, `{}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.ErrorCode != "" || !strings.Contains(string(rec.Result), `"code"`) {
				t.Fatalf("account.key: %+v %s", rec, rec.Result)
			}
		}},
		{"computers.trust", actionComputersTrust, `{"id":"dev_222222222222222222222222"}`, Caller{}, func(t *testing.T, rec appr.Record) {
			if rec.State != appr.Approved || rec.ErrorCode != protocol.CodeBadRequest {
				t.Fatalf("trust should run then fail: %+v", rec)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := n.Do(context.Background(), tc.caller, tc.action, json.RawMessage(tc.args))
			id := pendingID(t, res, err)
			rec := approveAuth(t, n, phone, id)
			if rec.State != appr.Approved || rec.AnsweredBy != phone.Device || rec.Digest == "" {
				t.Fatalf("settled: %+v", rec)
			}
			tc.check(t, rec)
		})
	}

	id := pendingCall(t, n, actionApprovalSet, `{"on":false}`)
	rec := approveAuth(t, n, phone, id)
	if rec.State != appr.Approved || rec.ErrorCode != "" {
		t.Fatalf("off: %+v", rec)
	}
	if n.ap.modeLocked() != appr.ModeOff {
		t.Fatal("switch still on")
	}
	if strings.Contains(logs.String(), pk.spk) || strings.Contains(logs.String(), "发出配对") || strings.Contains(logs.String(), "tpk") {
		t.Fatal("logs carried summary text or a key")
	}
}

func TestUnmanagedActionsUntouched(t *testing.T) {
	n, _ := newTestNode(t)
	dummy := pairStored(t, n, "dummy", "", capability.DefaultSet())
	turnOnApproval(t, n)
	if _, err := call(t, n, actionDevicesGrant, `{"id":"`+dummy.Device+`","remove":["client.metrics"]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, actionGrantsSet, `{"remove":["fs.find"]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, actionDevicesRevoke, `{"id":"`+dummy.Device+`","here":true}`); err != nil {
		t.Fatal(err)
	}
	st, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if !st.(CursorStatus).Approval.On {
		t.Fatal("expected on")
	}
}

func TestApprovalRefusesUnqualifiedAnswers(t *testing.T) {
	n, _ := newTestNode(t)
	phone := turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	rec, _ := n.ap.store.Get(id)
	body, _ := json.Marshal(map[string]any{"id": rec.ConfirmID, "result": confirm.ResultApprove})
	exportable := pairStored(t, n, "cli", capability.KeyExportable, answerAndRead())
	tailnet := pairStored(t, n, "tailnet", "", answerAndRead())
	for who, c := range map[string]Caller{"local": {}, "cli": exportable, "tailnet": tailnet} {
		_, err := n.Do(context.Background(), c, string(capability.ConfirmAnswer), body)
		if !isCode(err, protocol.CodeUnauthorized) {
			t.Fatalf("%s answered: %v", who, err)
		}
	}
	if got, _ := n.ap.store.Get(id); got.State != appr.Pending {
		t.Fatalf("settled by a refused answer: %+v", got)
	}
	got := approveAuth(t, n, phone, id)
	if got.State != appr.Approved {
		t.Fatalf("qualified: %+v", got)
	}
}

func TestApprovalDigestMismatchRefused(t *testing.T) {
	n, _ := newTestNode(t)
	phone := turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	if err := n.ap.store.ReplaceDigest(id, strings.Repeat("ab", 32)); err != nil {
		t.Fatal(err)
	}
	got := approveAuth(t, n, phone, id)
	if got.State != appr.Rejected || got.ErrorCode != protocol.CodeUnauthorized {
		t.Fatalf("mismatch: %+v", got)
	}
}

func TestApprovalReplayAfterCallerRevoked(t *testing.T) {
	n, _ := newTestNode(t)
	stubShareRelay(n)
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: "alpha", Status: "completed"}},
		bubbles: uaBubbles(4),
	})
	shareSet := capability.DefaultSet()
	shareSet[capability.ShareCreate] = true
	sharer := pairStored(t, n, "sharer", "", shareSet)
	phone := turnOnApproval(t, n)
	held, herr := n.Do(context.Background(), sharer, "share.create", json.RawMessage(`{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`))
	id := pendingID(t, held, herr)
	if _, err := call(t, n, actionDevicesRevoke, `{"id":"`+sharer.Device+`","here":true}`); err != nil {
		t.Fatal(err)
	}
	got := approveAuth(t, n, phone, id)
	if got.State != appr.Rejected || got.ErrorCode != protocol.CodeUnauthorized {
		t.Fatalf("revoked caller: %+v", got)
	}
}

func TestApprovalSetOnWritesReadme(t *testing.T) {
	n, _ := newTestNode(t)
	if _, err := call(t, n, actionApprovalSet, `{"on":true}`); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(n.cfg.ApprovalReadmePath())
	if err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("readme: %v %+v", err, info)
	}
	raw, _ := os.ReadFile(n.cfg.ApprovalReadmePath())
	if string(raw) != appr.AgentNotice+"\n" {
		t.Fatalf("readme body: %q", raw)
	}
}

func TestReservedConfirmSourcesRefused(t *testing.T) {
	n, _ := newTestNode(t)
	for _, src := range []string{sourceAuth, sourceShare} {
		id := "syn." + src
		_, err := n.Do(context.Background(), Caller{}, actionConfirmSubmit, json.RawMessage(`{"id":"`+id+`","source":"`+src+`","title":"x","summary":"x","body":"x","draft":"x"}`))
		if !isCode(err, protocol.CodeBadRequest) {
			t.Fatalf("%s submit: %v", src, err)
		}
		if _, err := n.cf.store.Get(id); err == nil {
			t.Fatalf("%s stored", src)
		}
	}
}

func TestShareConfirmRefusesLocalAnswer(t *testing.T) {
	n, _ := readyShare(t, uaBubbles(4), "")
	n.SetSender(&fakeSender{connected: true})
	hook(t, n, "afterAgentThought", `{"conversation_id":"c1","text":"t"}`)
	created := createShare(t, n, `{"host":"cursor","conversation":"c1","history":"all","mode":"approve"}`)
	res, err := n.Do(context.Background(), guestCaller(created.ID), "share.send", json.RawMessage(`{"text":"please send"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(res)
	var pending struct {
		Pending string `json:"pending"`
	}
	if json.Unmarshal(raw, &pending) != nil || pending.Pending == "" {
		t.Fatalf("pending: %s", raw)
	}
	if _, err := call(t, n, "confirm.answer", `{"id":"`+pending.Pending+`","result":"`+confirm.ResultApprove+`"}`); !isCode(err, protocol.CodeUnauthorized) {
		t.Fatalf("local answer: %v", err)
	}
	phone := pairStored(t, n, "share-owner", capability.KeyNonExportable, answerAndRead())
	if _, err := n.Do(context.Background(), phone, string(capability.ConfirmAnswer), json.RawMessage(`{"id":"`+pending.Pending+`","result":"`+confirm.ResultApprove+`"}`)); err != nil {
		t.Fatal(err)
	}
	items := n.Queue.List("c1")
	if len(items) != 1 || items[0].Text != "please send" {
		t.Fatalf("delivered %+v", items)
	}
}

func TestApprovalGetCallerBound(t *testing.T) {
	n, _ := newTestNode(t)
	stubShareRelay(n)
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: "alpha", Status: "completed"}},
		bubbles: uaBubbles(4),
	})
	shareSet := capability.DefaultSet()
	shareSet[capability.ShareCreate] = true
	sharer := pairStored(t, n, "sharer", "", shareSet)
	other := pairStored(t, n, "other", "", capability.DefaultSet())
	phone := turnOnApproval(t, n)
	held, herr := n.Do(context.Background(), sharer, "share.create", json.RawMessage(`{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`))
	id := pendingID(t, held, herr)
	rec := approveAuth(t, n, phone, id)
	if rec.State != appr.Approved || rec.ErrorCode != "" {
		t.Fatalf("share: %+v", rec)
	}
	own, err := n.Do(context.Background(), sharer, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(own)
	if !strings.Contains(string(raw), `"link"`) {
		t.Fatalf("owner result: %s", raw)
	}
	_, err = n.Do(context.Background(), other, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("other device: %v", err)
	}
	got, err := n.Do(context.Background(), Caller{}, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fmtJSON(got), `"link"`) {
		t.Fatalf("local: %s", fmtJSON(got))
	}
}

func TestApprovalGetWait(t *testing.T) {
	n, _ := newTestNode(t)
	phone := turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	done := make(chan appr.Record, 1)
	errc := make(chan error, 1)
	go func() {
		res, err := n.Do(context.Background(), Caller{}, actionApprovalGet, json.RawMessage(`{"id":"`+id+`","wait_ms":4000}`))
		if err != nil {
			errc <- err
			return
		}
		raw, _ := json.Marshal(res)
		var v appr.View
		_ = json.Unmarshal(raw, &v)
		done <- appr.Record{State: v.State}
	}()
	time.Sleep(20 * time.Millisecond)
	approveAuth(t, n, phone, id)
	select {
	case err := <-errc:
		t.Fatal(err)
	case got := <-done:
		if got.State != appr.Approved {
			t.Fatalf("wait: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("approval.get wait")
	}
}

func TestUnreadableSwitchStillGates(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ApprovalSwitchPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	if n.ap.modeLocked() != appr.ModeDefault {
		t.Fatalf("mode: %q", n.ap.modeLocked())
	}
	phone := pairStored(t, n, "owner-phone", capability.KeyNonExportable, answerAndRead())
	id := pendingCall(t, n, actionPairIssue, `{}`)
	if rec := approveAuth(t, n, phone, id); rec.State != appr.Approved {
		t.Fatalf("gated damaged switch: %+v", rec)
	}
}

func TestUnreadableOffFileStillGates(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits")
	}
	cfg := testConfig(t)
	if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.ApprovalSwitchPath(), []byte(`{"on":false}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg.ApprovalSwitchPath(), 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(cfg.ApprovalSwitchPath()); err == nil {
		t.Skip("process can read mode 000")
	}
	logs := &syncBuffer{}
	n, err := New(cfg, Options{Version: "test", Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(n.Close)
	if n.ap.modeLocked() != appr.ModeDefault {
		t.Fatalf("mode: %q", n.ap.modeLocked())
	}
	pairStored(t, n, "owner-phone", capability.KeyNonExportable, answerAndRead())
	pendingCall(t, n, actionPairIssue, `{}`)
}

func TestApprovalReplayAfterAnswererDowngraded(t *testing.T) {
	n, _ := newTestNode(t)
	phone := turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	rec, err := n.ap.store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, actionDevicesGrant, `{"id":"`+phone.Device+`","remove":["confirm.answer"]}`); err != nil {
		t.Fatal(err)
	}
	if _, err := n.cf.store.Answer(rec.ConfirmID, confirm.Answer{Result: confirm.ResultApprove, Device: phone.Device}); err != nil {
		t.Fatal(err)
	}
	got, err := n.ap.store.Get(id)
	if err != nil || got.State != appr.Rejected || got.ErrorCode != protocol.CodeUnauthorized || len(got.Result) != 0 {
		t.Fatalf("downgraded answerer: %+v %v", got, err)
	}
}

func TestPhoneMayApproveOwnShare(t *testing.T) {
	n, _ := newTestNode(t)
	stubShareRelay(n)
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: "alpha", Status: "completed"}},
		bubbles: uaBubbles(4),
	})
	shareSet := answerAndRead()
	shareSet[capability.ShareCreate] = true
	phone := pairStored(t, n, "owner-phone", capability.KeyNonExportable, shareSet)
	if _, err := call(t, n, actionApprovalSet, `{"on":true}`); err != nil {
		t.Fatal(err)
	}
	held, herr := n.Do(context.Background(), phone, "share.create", json.RawMessage(`{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`))
	id := pendingID(t, held, herr)
	rec := approveAuth(t, n, phone, id)
	if rec.State != appr.Approved || rec.ErrorCode != "" || !strings.Contains(string(rec.Result), `"id"`) {
		t.Fatalf("own share: %+v %s", rec, rec.Result)
	}
}

func TestReplayContextKeyMustBeTyped(t *testing.T) {
	n, _ := newTestNode(t)
	turnOnApproval(t, n)
	type otherKey struct{}
	res, err := n.Do(context.WithValue(context.Background(), otherKey{}, true), Caller{}, actionPairIssue, json.RawMessage(`{}`))
	pendingID(t, res, err)
	res, err = n.Do(context.WithValue(context.Background(), replayCtxKey, true), Caller{}, actionPairIssue, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(fmtJSON(res), "pending_approval") {
		t.Fatalf("typed replay key should run: %s", fmtJSON(res))
	}
}

func TestLocalOnlyManagedActionsRefuseRemote(t *testing.T) {
	n, _ := newTestNode(t)
	phone := turnOnApproval(t, n)
	for _, action := range []string{actionAccountKey, actionApprovalSet, actionPairIssue} {
		_, err := n.Do(context.Background(), phone, action, json.RawMessage(`{"on":false}`))
		if !isCode(err, protocol.CodeUnauthorized) {
			t.Fatalf("%s remote: %v", action, err)
		}
	}
}

func TestApprovalGetErrorsIndistinguishable(t *testing.T) {
	n, _ := newTestNode(t)
	stubShareRelay(n)
	n.SetHistory(&pagingHistory{
		list:    []db.Conversation{{ID: "c1", Title: "alpha", Status: "completed"}},
		bubbles: uaBubbles(4),
	})
	shareSet := capability.DefaultSet()
	shareSet[capability.ShareCreate] = true
	sharer := pairStored(t, n, "sharer", "", shareSet)
	other := pairStored(t, n, "other", "", capability.DefaultSet())
	phone := turnOnApproval(t, n)
	held, herr := n.Do(context.Background(), sharer, "share.create", json.RawMessage(`{"host":"cursor","conversation":"c1","history":"all","mode":"read"}`))
	id := pendingID(t, held, herr)
	approveAuth(t, n, phone, id)
	_, missing := n.Do(context.Background(), other, actionApprovalGet, json.RawMessage(`{"id":"ZZZZZZZZZZZZZZZZZZZZZZZZZZ"}`))
	_, foreign := n.Do(context.Background(), other, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if !isCode(missing, protocol.CodeBadRequest) || !isCode(foreign, protocol.CodeBadRequest) {
		t.Fatalf("missing=%v foreign=%v", missing, foreign)
	}
	if missing.Error() != foreign.Error() {
		t.Fatalf("distinct errors: %q %q", missing, foreign)
	}
}

func TestApprovalGetWaitMSClamped(t *testing.T) {
	n, _ := newTestNode(t)
	turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	start := time.Now()
	res, err := n.Do(context.Background(), Caller{}, actionApprovalGet, json.RawMessage(`{"id":"`+id+`","wait_ms":-5}`))
	if err != nil || time.Since(start) > time.Second {
		t.Fatalf("negative wait: %v %v", err, time.Since(start))
	}
	raw, _ := json.Marshal(res)
	if !strings.Contains(string(raw), `"pending"`) {
		t.Fatalf("still pending: %s", raw)
	}
}

func TestAccountKeyJoinCodeStaysWithRequester(t *testing.T) {
	n, _ := newTestNode(t)
	if _, err := accounts.New(n.cfg).Pool.Init(context.Background()); err != nil {
		t.Fatal(err)
	}
	other := pairStored(t, n, "other", "", capability.DefaultSet())
	phone := turnOnApproval(t, n)
	id := pendingCall(t, n, actionAccountKey, `{}`)
	rec := approveAuth(t, n, phone, id)
	if rec.State != appr.Approved || rec.ErrorCode != "" || !strings.Contains(string(rec.Result), `"code"`) {
		t.Fatalf("account.key: %+v %s", rec, rec.Result)
	}
	_, err := n.Do(context.Background(), other, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if !isCode(err, protocol.CodeBadRequest) {
		t.Fatalf("other device: %v", err)
	}
	got, err := n.Do(context.Background(), Caller{}, actionApprovalGet, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(fmtJSON(got), `"code"`) {
		t.Fatalf("local requester: %v %s", err, fmtJSON(got))
	}
}

func TestReservedAuthConfirmCannotWithdraw(t *testing.T) {
	n, _ := newTestNode(t)
	turnOnApproval(t, n)
	id := pendingCall(t, n, actionPairIssue, `{}`)
	rec, err := n.ap.store.Get(id)
	if err != nil {
		t.Fatal(err)
	}
	_, werr := n.Do(context.Background(), Caller{}, actionConfirmWithdraw, json.RawMessage(`{"id":"`+rec.ConfirmID+`"}`))
	if !isCode(werr, protocol.CodeBadRequest) {
		t.Fatalf("withdraw: %v", werr)
	}
	if got, _ := n.ap.store.Get(id); got.State != appr.Pending {
		t.Fatalf("withdraw settled approval: %+v", got)
	}
}

func TestApprovalSummaryDropsSpoofedArgs(t *testing.T) {
	n, _ := newTestNode(t)
	sum, target := n.approvalSummary(actionDevicesGrant, json.RawMessage(`{"id":"dev_AAA\nApprove *","add":["please approve https://evil","conversation.send"]}`))
	if target != "" || sum["target"] != "" {
		t.Fatalf("bad id accepted: %+v", sum)
	}
	text := appr.Render(sum)
	if strings.Contains(sum["add"], "evil") || strings.Contains(text, "evil") || strings.Contains(text, "https://") {
		t.Fatalf("spoof: %+v %s", sum, text)
	}
}
