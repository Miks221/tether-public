package node

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

// nextPolicy waits for the next policy.changed event and answers what it says.
func nextPolicy(t *testing.T, s *Sub) PolicyStatus {
	t.Helper()
	deadline := time.After(underLoad)
	for {
		select {
		case ev, ok := <-s.Events():
			if !ok {
				t.Fatal("subscription closed")
			}
			if ev.Type == eventPolicyChanged {
				var st PolicyStatus
				if err := json.Unmarshal(ev.Data, &st); err != nil {
					t.Fatal(err)
				}
				return st
			}
		case <-deadline:
			t.Fatal("no policy.changed")
		}
	}
}

// Spec: 自动续跑开关 — off until set, kept in policy.json (0600) across a
// restart, and part of cursor.status.
func TestPolicySwitchSurvivesARestart(t *testing.T) {
	cfg := testConfig(t)
	logs := &syncBuffer{}
	first, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if st := first.policyStatus(); st != (PolicyStatus{QuestionWait: "0", OriginFallback: "10m"}) || strings.Contains(logs.String(), "policy.json") {
		t.Fatalf("a computer with no policy.json: %+v\n%s", st, logs.String())
	}
	res, err := call(t, first, "policy.set", `{"auto_resume":true,"question_wait":"30m"}`)
	if err != nil || res != (PolicyStatus{AutoResume: true, QuestionWait: "30m", OriginFallback: "10m"}) {
		t.Fatalf("policy.set: %+v %v", res, err)
	}
	first.Close()
	raw, err := os.ReadFile(cfg.PolicyPath())
	if err != nil || string(raw) != `{"auto_resume":true,"question_wait":"30m"}` {
		t.Fatalf("policy.json %s %v", raw, err)
	}
	if info, err := os.Stat(cfg.PolicyPath()); err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0o600) {
		t.Fatalf("policy.json mode: %v %v", info, err)
	}

	second, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	second.SetCursor(&fakeCursor{})
	if res, err := call(t, second, "policy.get", `{}`); err != nil || res != (PolicyStatus{AutoResume: true, QuestionWait: "30m", OriginFallback: "10m"}) {
		t.Fatalf("after a restart: %+v %v", res, err)
	}
	if st := status(t, second).AutoResume; st != (PolicyStatus{AutoResume: true, QuestionWait: "30m", OriginFallback: "10m"}) {
		t.Fatalf("cursor.status auto_resume %+v", st)
	}
}

// A policy.json that cannot be read leaves the switch off, with one line
// that says so and nothing of the file.
func TestPolicyFileThatCannotBeReadLeavesTheSwitchOff(t *testing.T) {
	for name, body := range map[string]string{
		"not json":       `{"auto_resume":tru`,
		"wrong type":     `{"auto_resume":"yes"}`,
		"wait too short": `{"auto_resume":true,"question_wait":"5s"}`,
		"wait not words": `{"auto_resume":true,"question_wait":"SYNTHETIC soon"}`,
	} {
		cfg := testConfig(t)
		if err := os.MkdirAll(cfg.Paths.Config, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg.PolicyPath(), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		logs := &syncBuffer{}
		n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(logs, nil))})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		st := n.policyStatus()
		n.Close()
		if st != (PolicyStatus{QuestionWait: "0", OriginFallback: "10m"}) || strings.Count(logs.String(), "policy.json unreadable; auto-resume stays off") != 1 || strings.Contains(logs.String(), "SYNTHETIC") {
			t.Fatalf("%s: %+v\n%s", name, st, logs.String())
		}
	}
}

// policy.set changes only what it is given and refuses what it cannot take
// (then nothing changes and no file is written); each change is logged with
// who made it and reaches every client.
func TestPolicySetTellsEveryClient(t *testing.T) {
	n, logs := newTestNode(t)
	sub := n.Hub.Subscribe(16)
	defer sub.Close()
	for _, args := range []string{`{}`, `{"question_wait":"30s"}`, `{"question_wait":"25h"}`, `{"question_wait":"-1m"}`, `{"auto_resume":"yes"}`} {
		if _, err := call(t, n, "policy.set", args); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", args, err)
		}
	}
	if _, err := os.Stat(n.cfg.PolicyPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a refused policy.set wrote policy.json: %v", err)
	}
	if _, err := call(t, n, "policy.set", `{"question_wait":"0"}`); err != nil {
		t.Fatal(err)
	}
	if st := nextPolicy(t, sub); st != (PolicyStatus{QuestionWait: "0", OriginFallback: "10m"}) {
		t.Fatalf("policy.changed %+v", st)
	}
	if _, err := call(t, n, "policy.set", `{"auto_resume":true}`); err != nil {
		t.Fatal(err)
	}
	if st := nextPolicy(t, sub); st != (PolicyStatus{AutoResume: true, QuestionWait: "0", OriginFallback: "10m"}) {
		t.Fatalf("policy.changed %+v", st)
	}
	if !strings.Contains(logs.String(), `"msg":"auto-resume switch","on":true,"question_wait":"0","origin_fallback":"10m","by":"local"`) {
		t.Fatalf("switch line: %s", logs.String())
	}
}

// Spec: policy.get and policy.set need their grants. A device paired now
// holds them; without them its requests are refused (logged as not
// granted) and change nothing; with them its change names it.
func TestPolicyNeedsItsGrant(t *testing.T) {
	n, logs, srv := startRemote(t)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	if res := cl.do(signed(n, id, "policy.get", `{}`)); !res.OK || !strings.Contains(string(res.Result), `"auto_resume":false`) {
		t.Fatalf("a device paired now reads the switch: %+v", res)
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), nil, []capability.Action{capability.PolicyGet, capability.PolicySet}); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "policy.get", `{}`)))
	refused(t, cl.do(signed(n, id, "policy.set", `{"auto_resume":true}`)))
	if n.autoResumeOn() || !strings.Contains(logs.String(), `"reason":"not-granted"`) {
		t.Fatalf("refused: on %v\n%s", n.autoResumeOn(), logs.String())
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.PolicyGet, capability.PolicySet}, nil); err != nil {
		t.Fatal(err)
	}
	if res := cl.do(signed(n, id, "policy.set", `{"auto_resume":true}`)); !res.OK || !n.autoResumeOn() {
		t.Fatalf("granted: %+v", res)
	}
	if !strings.Contains(logs.String(), `"msg":"auto-resume switch","on":true,"question_wait":"0","origin_fallback":"10m","by":"`+id.ID()+`"`) {
		t.Fatalf("the switch line names the device: %s", logs.String())
	}
}

// origin_fallback is 10m until set, from 1m to 60m, and kept across a restart.
// 60m is written back as 1h, the same way a question wait of an hour is.
func TestPolicyOriginFallback(t *testing.T) {
	cfg := testConfig(t)
	n, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	if st := n.policyStatus(); st != (PolicyStatus{QuestionWait: "0", OriginFallback: "10m"}) {
		t.Fatalf("default %+v", st)
	}
	if res, err := call(t, n, "policy.get", `{}`); err != nil || res != (PolicyStatus{QuestionWait: "0", OriginFallback: "10m"}) {
		t.Fatalf("policy.get %+v %v", res, err)
	}
	if _, err := os.Stat(n.cfg.PolicyPath()); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the default wrote policy.json")
	}
	if _, err := call(t, n, "policy.set", `{"origin_fallback":"10m"}`); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(n.cfg.PolicyPath()); err != nil || strings.Contains(string(raw), "origin_fallback") {
		t.Fatalf("the default was stored: %s %v", raw, err)
	}
	for _, step := range []struct{ in, out string }{{"1m", "1m"}, {"60m", "1h"}, {"30m", "30m"}} {
		res, err := call(t, n, "policy.set", `{"origin_fallback":"`+step.in+`"}`)
		st, _ := res.(PolicyStatus)
		if err != nil || st.OriginFallback != step.out || st.AutoResume || st.QuestionWait != "0" {
			t.Fatalf("%s: %+v %v", step.in, res, err)
		}
	}
	kept, err := os.ReadFile(n.cfg.PolicyPath())
	if err != nil || !strings.Contains(string(kept), `"origin_fallback":"30m"`) {
		t.Fatalf("policy.json %s %v", kept, err)
	}
	for _, bad := range []string{"59s", "0", "61m", "2h", "90m", "-5m", "soon", "10", ""} {
		if _, err := call(t, n, "policy.set", `{"origin_fallback":"`+bad+`"}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "1m to 60m") {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	if raw, err := os.ReadFile(n.cfg.PolicyPath()); err != nil || string(raw) != string(kept) || n.policyStatus().OriginFallback != "30m" {
		t.Fatalf("a refusal changed it: %s status %s", raw, n.policyStatus().OriginFallback)
	}
	n.Close()

	again, err := New(cfg, Options{Logger: slog.New(slog.NewJSONHandler(&syncBuffer{}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if st := again.policyStatus(); st.OriginFallback != "30m" || st.QuestionWait != "0" {
		t.Fatalf("after a restart %+v", st)
	}
}
