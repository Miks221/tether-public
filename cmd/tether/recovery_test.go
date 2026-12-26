package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

func fakeCLIResult(t *testing.T, result string, args ...string) (int, string, string) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "result": json.RawMessage(result)})
	}))
	defer srv.Close()
	cfgPath, _ := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(cfg.Paths.State, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg.LocalTokenPath(), []byte("synthetic-token"), 0600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	args = append(args, "--config", cfgPath)
	code := run(args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestCLIModelSelectionLabelsTheFrontConversation(t *testing.T) {
	for _, conv := range []string{"", "c1"} {
		raw, _ := json.Marshal(map[string]string{"conversation": conv, "model_id": "default"})
		code, out, errOut := fakeCLIResult(t, string(raw), "models", "--set", "default")
		want := conv
		if want == "" {
			want = "前台对话"
		}
		if code != 0 || out != want+" now uses default"+string(rune(10)) {
			t.Fatalf("%d %q %s", code, out, errOut)
		}
	}
}

func TestCLIWindowFailureExitCode(t *testing.T) {
	for _, verb := range []string{"reload", "inspect"} {
		for _, jsonMode := range []bool{false, true} {
			for _, tc := range []struct {
				result string
				want   int
			}{
				{`[{"window":1,"error":"busy"},{"window":2,"error":"timeout"}]`, 1},
				{`[{"window":1,"error":"busy"},{"window":2,"result":{}}]`, 0},
				{`[]`, 1},
			} {
				args := []string{"cursor", verb}
				if jsonMode {
					args = append(args, "--json")
				}
				code, out, errOut := fakeCLIResult(t, tc.result, args...)
				if code != tc.want || (tc.result != "[]" && out == "") {
					t.Fatalf("%v: %d %q %s", args, code, out, errOut)
				}
			}
		}
	}
}

func TestCLIWaitsOnlyForDefinitePreSendReconnect(t *testing.T) {
	calls := 0
	_, err := callWithBridgeWait("conversation.send", func() (json.RawMessage, error) {
		calls++
		if calls < 3 {
			return nil, protocol.NewError(protocol.CodeUnavailable, protocol.SendBridgeReconnecting)
		}
		return json.RawMessage(`{"sent":true}`), nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("calls %d err %v", calls, err)
	}
	for _, e := range []error{errors.New("connection closed"), protocol.NewError(protocol.CodeUnavailable, "message may have gone out"), protocol.NewError(protocol.CodeUnauthorized, protocol.SendBridgeReconnecting)} {
		calls = 0
		_, err = callWithBridgeWait("conversation.send", func() (json.RawMessage, error) { calls++; return nil, e })
		if err != e || calls != 1 {
			t.Fatalf("ambiguous failure retried: %v %d", err, calls)
		}
	}
	calls = 0
	_, _ = callWithBridgeWait("agent.continue", func() (json.RawMessage, error) {
		calls++
		return nil, protocol.NewError(protocol.CodeUnavailable, protocol.SendBridgeReconnecting)
	})
	if calls != 1 {
		t.Fatal("continue can click Resume and must not be retried")
	}
	start := time.Now()
	_, err = callWithBridgeWait("conversation.send", func() (json.RawMessage, error) {
		return nil, protocol.NewError(protocol.CodeUnavailable, protocol.SendBridgeReconnecting)
	})
	if err == nil || time.Since(start) > 3*time.Second {
		t.Fatalf("unbounded wait: %v", err)
	}
}

func TestConfigSkeletonModelTermsPlaceholder(t *testing.T) {
	p := t.TempDir() + "/node.toml"
	if err := os.WriteFile(p, []byte(configSkeleton), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Policy.AutoAcceptModelTerms || time.Duration(cfg.Policy.ModelTermsGrace) != 3*time.Second || len(cfg.Cursor.Cards) != 0 {
		t.Fatalf("unsafe defaults: %+v", cfg.Policy)
	}
	start := strings.Index(configSkeleton, "# [[cursor.cards]]")
	if start < 0 {
		t.Fatal("placeholder missing")
	}
	block := strings.Split(configSkeleton[start:], "\n\n")[0]
	var lines []string
	for _, line := range strings.Split(block, "\n") {
		lines = append(lines, strings.TrimPrefix(line, "# "))
	}
	enabled := configSkeleton + "\n" + strings.Join(lines, "\n")
	if err := os.WriteFile(p, []byte(enabled), 0600); err != nil {
		t.Fatal(err)
	}
	cfg, err = config.Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Cursor.Cards) != 1 {
		t.Fatalf("cards %+v", cfg.Cursor.Cards)
	}
	r := cfg.Cursor.Cards[0]
	re, err := regexp.Compile(r.Text)
	if err != nil {
		t.Fatal(err)
	}
	if r.Class != "model-terms" || !re.MatchString("Review the terms of use for this model") || re.MatchString("Payment failed: manage billing") {
		t.Fatalf("placeholder %+v", r)
	}
	want := []string{"Accept", "Agree", "I Agree", "Accept and Continue", "Continue", "Use This Model"}
	if !reflect.DeepEqual(r.Accept, want) || !reflect.DeepEqual(r.Buttons, want) {
		t.Fatalf("labels %+v", r)
	}
}
