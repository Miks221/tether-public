package main

import (
	"strings"
	"testing"
)

const (
	originCursorID = "11111111-2222-4333-8444-555555555501"
	originCodexID  = "019a0000-0000-7000-8000-0000000000c1"
	originKiroID   = "sess_00000000-0000-4000-8000-00000000000a"
)

func clearOriginEnv(t *testing.T) {
	t.Helper()
	for _, e := range originEnv {
		t.Setenv(e.name, "")
	}
}

func codexNewCall(t *testing.T, extra ...string) (modelCall, int, string, string) {
	t.Helper()
	args := append([]string{"codex", "new", "--workspace", t.TempDir(), "--prompt", "hi"}, extra...)
	return runModelCLI(t, `{"conversation":"019a0000-0000-7000-8000-0000000000d1","first_turn":"running"}`, args...)
}

func TestOriginArgEnvCursor(t *testing.T) {
	clearOriginEnv(t)
	t.Setenv("CURSOR_CONVERSATION_ID", originCursorID)
	got, code, out, errOut := codexNewCall(t)
	if code != 0 || got.Args["from"] != "cursor:"+originCursorID {
		t.Fatalf("exit %d %+v\n%s%s", code, got, out, errOut)
	}
	if !strings.Contains(out, "started from cursor:"+originCursorID) || !strings.Contains(out, "tether codex read --conversation 019a0000-0000-7000-8000-0000000000d1") ||
		!strings.Contains(out, "tether codex answer") {
		t.Fatalf("no origin hint:\n%s", out)
	}
	clearOriginEnv(t)
	got, _, out, _ = codexNewCall(t)
	if _, ok := got.Args["from"]; ok || strings.Contains(out, "started from") {
		t.Fatalf("no agent, yet %+v\n%s", got, out)
	}
}

func TestOriginArgInnermostWins(t *testing.T) {
	clearOriginEnv(t)
	t.Setenv("CURSOR_CONVERSATION_ID", originCursorID)
	t.Setenv("KIRO_SESSION_ID", originKiroID)
	t.Setenv("CODEX_THREAD_ID", originCodexID)
	if got, code, _, errOut := codexNewCall(t); code != 0 || got.Args["from"] != "codex:"+originCodexID {
		t.Fatalf("exit %d %+v %s", code, got, errOut)
	}
	t.Setenv("CODEX_THREAD_ID", "")
	if got, _, _, _ := codexNewCall(t); got.Args["from"] != "kiro:"+originKiroID {
		t.Fatalf("%+v", got)
	}
	t.Setenv("KIRO_SESSION_ID", "not an id")
	if got, _, _, _ := codexNewCall(t); got.Args["from"] != "cursor:"+originCursorID {
		t.Fatalf("a malformed variable was not skipped: %+v", got)
	}
}

func TestOriginArgFromFlag(t *testing.T) {
	clearOriginEnv(t)
	t.Setenv("CURSOR_CONVERSATION_ID", originCursorID)
	if got, code, _, errOut := codexNewCall(t, "--from", "kiro:"+originKiroID); code != 0 || got.Args["from"] != "kiro:"+originKiroID {
		t.Fatalf("exit %d %+v %s", code, got, errOut)
	}
	for _, verb := range [][]string{
		{"new", "--prompt=hi"},
		{"kiro", "new", "--workspace", "/w", "--prompt", "hi"},
		{"dsh", "new", "--workspace", "/w", "--prompt", "hi"},
		{"antigravity", "new", "--workspace", "/w", "--prompt", "hi"},
	} {
		got, code, _, errOut := runModelCLI(t, `{"conversation":"x"}`, append(verb, "--from", "codex:"+originCodexID)...)
		if code != 0 || got.Args["from"] != "codex:"+originCodexID {
			t.Errorf("%v: exit %d %+v %s", verb, code, got, errOut)
		}
	}
}

func TestOriginArgRemoteRejectsFrom(t *testing.T) {
	clearOriginEnv(t)
	code, _, errOut := tether(t, "", "codex", "new", "--node", "http://100.64.0.9:8443", "--workspace", "/w", "--prompt", "hi", "--from", "cursor:"+originCursorID)
	if code != 2 || !strings.Contains(errOut, "--from") {
		t.Fatalf("exit %d %s", code, errOut)
	}
	t.Setenv("CURSOR_CONVERSATION_ID", originCursorID)
	c := newCLIFlags("codex new", &strings.Builder{})
	from := addFromFlag(c)
	if err := c.fs.Parse([]string{"--node", "http://100.64.0.9:8443"}); err != nil {
		t.Fatal(err)
	}
	if got, err := originArg(c, *from); err != nil || got != "" {
		t.Fatalf("a remote target took %q %v", got, err)
	}
}

func TestOriginArgInvalid(t *testing.T) {
	clearOriginEnv(t)
	for _, from := range []string{"cursor", "cursor:", ":" + originCursorID, "slack:" + originCursorID, "cursor:$(touch x)", "cursor:a b", "codex:-x"} {
		if _, code, _, errOut := codexNewCall(t, "--from", from); code != 2 || !strings.Contains(errOut, "--from") {
			t.Errorf("%q: exit %d %s", from, code, errOut)
		}
	}
}

func TestAnswerSendsAgentTag(t *testing.T) {
	clearOriginEnv(t)
	t.Setenv("CURSOR_CONVERSATION_ID", originCursorID)
	agent := "cursor:" + originCursorID
	for _, c := range []struct {
		args   []string
		action string
	}{
		{[]string{"codex", "answer", "--conversation", "c1", "--request", "r1", "--option", "accept", "--token", "TOK"}, "codex.interaction.respond"},
		{[]string{"kiro", "answer", "--conversation", "c1", "--request", "r1", "--text", "main", "--token", "TOK"}, "kiro.interaction.respond"},
		{[]string{"dsh", "answer", "--conversation", "c1", "--request", "r1", "--text", "main", "--token", "TOK"}, "dsh.interaction.respond"},
		{[]string{"antigravity", "answer", "--conversation", "c1", "--request", "r1", "--option", "o1", "--token", "TOK"}, "antigravity.interaction.respond"},
		{[]string{"answer", "--conversation=c1", "--card", "card1", "--action", "approve", "--token", "TOK"}, "cursor.interaction.respond"},
		{[]string{"ask", "--conversation=c1", "--tool-call", "tc1", "--skip", "--token", "TOK"}, "cursor.ask.respond"},
	} {
		got, code, _, errOut := runModelCLI(t, `{"answered":true}`, c.args...)
		if code != 0 || got.Action != c.action || got.Args["agent"] != agent || got.Args["token"] != "TOK" {
			t.Errorf("%v: exit %d %+v %s", c.args, code, got, errOut)
		}
	}
	clearOriginEnv(t)
	got, code, _, errOut := runModelCLI(t, `{"answered":true}`, "codex", "answer", "--conversation", "c1", "--request", "r1", "--option", "accept")
	if _, tagged := got.Args["agent"]; code != 0 || tagged {
		t.Fatalf("the owner's terminal tagged an agent: exit %d %+v %s", code, got, errOut)
	}
	if code, _, errOut := tether(t, "", "answer", "--conversation", "c1", "--card", "k", "--action", "always"); code != 2 || !strings.Contains(errOut, "approve or reject") {
		t.Fatalf("a non-one-time action: exit %d %s", code, errOut)
	}
}
