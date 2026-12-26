package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
)

func TestCLIMessageRefusesTheVerbsOptionsAfterIt(t *testing.T) {
	var mu sync.Mutex
	var got modelCall
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/local/rpc" {
			http.Error(w, "unexpected path", http.StatusBadRequest)
			return
		}
		mu.Lock()
		_ = json.NewDecoder(r.Body).Decode(&got)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"sent":true}}`))
	}))
	defer srv.Close()
	cfg, state := writeTestConfig(t, strings.TrimPrefix(srv.URL, "http://"))
	writeToken(t, state, testToken)
	runVerb := func(args ...string) (modelCall, int, string) {
		t.Helper()
		mu.Lock()
		got = modelCall{}
		mu.Unlock()
		var out, errOut bytes.Buffer
		code := run(args, strings.NewReader("from stdin\n"), &out, &errOut)
		mu.Lock()
		defer mu.Unlock()
		return got, code, errOut.String()
	}
	send := func(id, text string) modelCall {
		return modelCall{Action: "conversation.send", Args: map[string]any{"id": id, "text": text}}
	}

	refused := [][]string{
		{"send", "--config", cfg, "--conversation", "c1", "hello", "--config", "other.toml"},
		{"send", "--config", cfg, "--conversation", "c1", "hello", "-config", "other.toml"},
		{"send", "--config", cfg, "--conversation", "c1", "hello", "--config=other.toml"},
		{"send", "--config", cfg, "hello", "-conversation=c2"},
		{"send", "--config", cfg, "--conversation", "c1", "hello", "--model", "m"},
		{"send", "--config", cfg, "--conversation", "c1", "hello", "--json", "--", "tail"},
		// this "--" is --model's value, not the end of the options
		{"send", "--config", cfg, "--conversation", "c1", "--model", "--", "hi", "--config", "x"},
		{"codex", "send", "--config", cfg, "--conversation", "c1", "hello", "--effort", "high"},
		{"kiro", "send", "--config", cfg, "--conversation", "c1", "hello", "--node=http://100.64.0.1:1"},
		{"queue", "edit", "--config", cfg, "--conversation", "c1", "--item", "i1", "text", "--position", "2"},
	}
	for _, args := range refused {
		call, code, errOut := runVerb(args...)
		if code != 2 || !strings.Contains(errOut, "must come before the message") {
			t.Errorf("%q: exit %d stderr %q, want exit 2 naming the misplaced option", args, code, errOut)
		}
		if call.Action != "" {
			t.Errorf("%q: sent %+v despite the misplaced option", args, call)
		}
	}

	accepted := []struct {
		args []string
		want modelCall
	}{
		{[]string{"send", "--config", cfg, "--conversation", "c1", "--", "--config", "other.toml"}, send("c1", "--config other.toml")},
		{[]string{"send", "--config", cfg, "--conversation", "c1", "hello", "--", "--config", "x"}, send("c1", "hello --config x")},
		{[]string{"send", "--config", cfg, "--conversation", "c1", "--", "-"}, send("c1", "-")},
		{[]string{"send", "--config", cfg, "--conversation", "c1", "say", "--foo", "and", "a--config", "--"}, send("c1", "say --foo and a--config")},
		{[]string{"send", "--config", cfg, "--conversation", "c1", "use --config here"}, send("c1", "use --config here")},
		{[]string{"send", "--config", cfg, "--conversation", "c1", "-"}, send("c1", "from stdin")},
		{[]string{"codex", "send", "--config", cfg, "--conversation", "c1", "--", "--effort", "high"},
			modelCall{Action: "codex.conversation.send", Args: map[string]any{"id": "c1", "text": "--effort high"}}},
	}
	for _, tc := range accepted {
		call, code, errOut := runVerb(tc.args...)
		if code != 0 || !reflect.DeepEqual(call, tc.want) {
			t.Errorf("%q: exit %d got %+v want %+v stderr %q", tc.args, code, call, tc.want, errOut)
		}
	}
}
