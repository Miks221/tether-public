package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/node"
)

func printed(host, conv string, page map[string]any) string {
	raw, _ := json.Marshal(page)
	var b bytes.Buffer
	printAsks(&b, host, conv, raw)
	return b.String()
}

func TestPrintAsksTokenLocal(t *testing.T) {
	page := map[string]any{
		"asks": []map[string]any{{"tool_call_id": "it's", "kind": "permission", "title": "MCP 确认",
			"options": []map[string]any{{"id": "accept", "name": "允许"}, {"id": "decline", "name": "拒绝"}}}},
		"origin":     map[string]any{"host": "cursor", "title": "fix the build"},
		"delegation": map[string]any{"it's": map[string]any{"delegable": true, "token": "TOK"}},
	}
	out := printed("codex", "c1", page)
	for _, want := range []string{
		"started from a cursor conversation: fix the build",
		`tether codex answer --conversation 'c1' --request 'it'\''s' --option 'accept' --token 'TOK'`,
		`--option 'decline' --token 'TOK'`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	page["interactions"] = []map[string]any{{"card": "card1", "kind": "mcp", "title": "MCP", "actions": []string{"approve", "reject"}}}
	page["delegation"] = map[string]any{"card1": map[string]any{"delegable": true, "token": "T2"}}
	page["asks"] = []map[string]any{{"tool_call_id": "q1", "questions": []map[string]any{{"id": "a", "prompt": "Which?", "options": []map[string]any{{"id": "x", "label": "X"}}}}}}
	page["delegation"].(map[string]any)["q1"] = map[string]any{"delegable": true, "token": "T3"}
	out = printed("cursor", "c2", page)
	for _, want := range []string{
		`tether answer --conversation 'c2' --card 'card1' --action approve --token 'T2'`,
		`tether ask --conversation 'c2' --tool-call 'q1' --pick 'a=x' --token 'T3'`,
		`--tool-call 'q1' --skip --token 'T3'`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	delete(page, "origin")
	delete(page, "delegation")
	if out = printed("cursor", "c2", page); strings.Contains(out, "--token") || strings.Contains(out, "phone") || !strings.Contains(out, "--action reject") {
		t.Fatalf("a conversation no agent started:\n%s", out)
	}
}

func TestPrintAsksPhoneOnly(t *testing.T) {
	page := map[string]any{
		"asks": []map[string]any{{"tool_call_id": "cmd-1", "kind": "permission", "title": "运行命令", "detail": "rm -rf build",
			"options": []map[string]any{{"id": "accept", "name": "仅这一次"}}}},
		"origin":     map[string]any{"host": "kiro"},
		"delegation": map[string]any{"cmd-1": map[string]any{"delegable": false}},
	}
	out := printed("codex", "c1", page)
	if !strings.Contains(out, "only on the phone") || strings.Contains(out, "tether codex answer") || !strings.Contains(out, "started from a kiro conversation\n") {
		t.Fatalf("%s", out)
	}
}

// A Molten MCP card prints what it would run, so an agent can decide from
// read alone; a cut card says so and gets no command that approves it.
func TestPrintAsksMoltenFields(t *testing.T) {
	page := map[string]any{
		"interactions": []map[string]any{{"card": "mcp-1", "kind": "mcp", "title": "MCP 工具待批准", "actions": []string{"approve", "reject"},
			"fields": []map[string]any{
				{"label": "服务", "value": "docs"},
				{"label": "工具", "value": "search"},
				{"label": "破坏性", "value": "否"},
				{"label": "query", "value": "release notes\nline two", "mono": true},
				{"label": "filter", "value": map[string]any{"path": "/srv/app", "limit": 3}},
			}}},
		"origin":     map[string]any{"host": "codex"},
		"delegation": map[string]any{"mcp-1": map[string]any{"delegable": true, "token": "T"}},
	}
	out := printed("cursor", "c1", page)
	for _, want := range []string{
		"    服务: docs\n", "    工具: search\n", "    破坏性: 否\n",
		"    query: release notes\n      line two\n",
		`    filter: {"limit":3,"path":"/srv/app"}`,
		`--card 'mcp-1' --action approve --token 'T'`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

func TestPrintAsksShortenedMark(t *testing.T) {
	page := map[string]any{
		"asks": []map[string]any{{"tool_call_id": "tc-cut", "kind": "permission", "tool": "execute", "title": "Run command", "detail": "make\nmake install", "shortened": true,
			"options": []map[string]any{{"id": "o-allow", "name": "Allow", "kind": "allow_once"}, {"id": "o-reject", "name": "Reject", "kind": "reject_once"}}}},
	}
	out := printed("kiro", "k1", page)
	for _, want := range []string{"    tool: execute\n", "    make\n    make install\n", "cut to fit", "--option 'o-reject'"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	if strings.Contains(out, "o-allow'") {
		t.Errorf("a cut card offers an approval:\n%s", out)
	}
	page["asks"] = []map[string]any{{"tool_call_id": "q-big", "kind": "question", "oversize": true}}
	if out = printed("dsh", "d1", page); !strings.Contains(out, "too long to show here") || strings.Contains(out, "--text") {
		t.Errorf("an oversize card:\n%s", out)
	}
	page["asks"] = []map[string]any{{"tool_call_id": "q-cut", "truncated": true, "questions": []map[string]any{{"id": "a", "prompt": "Which?", "options": []map[string]any{{"id": "x", "label": "X"}}}}}}
	if out = printed("cursor", "c1", page); !strings.Contains(out, "cut to fit") || !strings.Contains(out, "--tool-call 'q-cut' --skip") || strings.Contains(out, "--pick") {
		t.Errorf("a cut form:\n%s", out)
	}
	page["asks"] = []map[string]any{{"tool_call_id": "q-huge", "oversize": true}}
	if out = printed("cursor", "c1", page); !strings.Contains(out, "too long to show here") || !strings.Contains(out, "tether ask --conversation 'c1' --tool-call 'q-huge' --skip") {
		t.Errorf("an oversize form:\n%s", out)
	}
}

// A Cursor form whose ids --pick cannot name gets the skip line alone.
func TestPrintAsksFormIDsNotNamed(t *testing.T) {
	for name, q := range map[string]map[string]any{
		"open mark": {"id": "q1", "prompt": "Which?", "options": []map[string]any{{"id": node.FormOpen, "label": "Left"}}},
		"comma":     {"id": "q1", "prompt": "Which?", "options": []map[string]any{{"id": "a,b", "label": "Left"}}},
		"equals":    {"id": "q=1", "prompt": "Which?", "options": []map[string]any{{"id": "a", "label": "Left"}}},
		// a form with one question that has options and one that has none
		"one without options": {"id": "q=1", "prompt": "Why?"},
	} {
		page := map[string]any{"asks": []map[string]any{{"tool_call_id": "tc", "kind": "question", "title": "card", "questions": []map[string]any{q}}}}
		if name == "one without options" {
			page["asks"].([]map[string]any)[0]["questions"] = []map[string]any{{"id": "q0", "prompt": "Which?", "options": []map[string]any{{"id": "a", "label": "Left"}}}, q}
		}
		got := commandLines(printed("cursor", "conv", page))
		if len(got) != 1 || !strings.HasSuffix(got[0], "--skip") {
			t.Errorf("%s: commands %q", name, got)
		}
	}
}

// commandLines is the answer commands printAsks wrote, without the note
// after a command.
func commandLines(out string) []string {
	var cmds []string
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "tether ") {
			continue
		}
		if i := strings.Index(line, "  #"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		cmds = append(cmds, line)
	}
	return cmds
}

// The commands printAsks shows for a card are the commands a delivered
// message carries for that card. One quoting rule has to serve both.
func TestPrintAsksMatchesAnswerCommands(t *testing.T) {
	const conv, token = "it's", "T'K"
	opt := func(id, name, kind string) map[string]any {
		m := map[string]any{"id": id, "name": name}
		if kind != "" {
			m["kind"] = kind
		}
		return m
	}
	ask := func(id, kind string, options []map[string]any, questions []map[string]any) map[string]any {
		m := map[string]any{"tool_call_id": id, "kind": kind, "title": "card"}
		if options != nil {
			m["options"] = options
		}
		if questions != nil {
			m["questions"] = questions
		}
		return m
	}
	type tc struct {
		name string
		host string
		ask  map[string]any
		it   map[string]any
		card node.AnswerCard
	}
	once := []map[string]any{opt("accept", "允许", "allow_once"), opt("a'b", "拒绝", "reject_once")}
	choices := []string{"accept", "a'b"}
	cases := []tc{
		{name: "codex permission", host: "codex", ask: ask("req", "permission", once, nil),
			card: node.AnswerCard{Host: "codex", Form: node.AnswerOption, Card: "req", Choices: choices}},
		{name: "codex question", host: "codex", ask: ask("q", "question", []map[string]any{opt("", "yes", "")}, nil),
			card: node.AnswerCard{Host: "codex", Form: node.AnswerText, Card: "q"}},
		{name: "kiro permission", host: "kiro", ask: ask("req", "permission", once, nil),
			card: node.AnswerCard{Host: "kiro", Form: node.AnswerOption, Card: "req", Choices: choices}},
		{name: "kiro question", host: "kiro", ask: ask("q", "question", []map[string]any{opt("", "main", "")}, nil),
			card: node.AnswerCard{Host: "kiro", Form: node.AnswerText, Card: "q"}},
		{name: "dsh permission", host: "dsh", ask: ask("req", "permission", once, nil),
			card: node.AnswerCard{Host: "dsh", Form: node.AnswerOption, Card: "req", Choices: choices}},
		{name: "dsh question", host: "dsh", ask: ask("q", "question", []map[string]any{opt("", "main", "")}, nil),
			card: node.AnswerCard{Host: "dsh", Form: node.AnswerText, Card: "q"}},
		{name: "dsh without options", host: "dsh", ask: ask("q", "input", nil, nil),
			card: node.AnswerCard{Host: "dsh", Form: node.AnswerText, Card: "q"}},
		{name: "antigravity permission", host: "antigravity", ask: ask("req", "permission", once, nil),
			card: node.AnswerCard{Host: "antigravity", Form: node.AnswerOption, Card: "req", Choices: choices}},
		{name: "antigravity question", host: "antigravity", ask: ask("q", "question", nil, nil),
			card: node.AnswerCard{Host: "antigravity", Form: node.AnswerText, Card: "q"}},
		{name: "cursor form", host: "cursor", ask: ask("tc", "question", nil, []map[string]any{
			{"id": "q1", "prompt": "Which?", "options": []map[string]any{{"id": "o1", "label": "Left"}, {"id": "o'2", "label": "Right"}}},
		}),
			card: node.AnswerCard{Host: "cursor", Form: node.AnswerPick, Card: "tc", Choices: []string{"q1=o1", "q1=o'2"}}},
		{name: "cursor two questions", host: "cursor", ask: ask("tc2", "question", nil, []map[string]any{
			{"id": "q1", "prompt": "Which?", "options": []map[string]any{{"id": "o1", "label": "Left"}, {"id": "o'2", "label": "Right"}}},
			{"id": "q2", "prompt": "When?", "options": []map[string]any{{"id": "a", "label": "Now"}}},
		}),
			card: node.AnswerCard{Host: "cursor", Form: node.AnswerPick, Card: "tc2", Choices: []string{"q1=o1", "q1=o'2", "q2=a"}}},
		{name: "cursor mcp", host: "cursor", it: map[string]any{"card": "mcp-1", "kind": "mcp", "title": "MCP", "actions": []string{"approve", "reject"}},
			card: node.AnswerCard{Host: "cursor", Form: node.AnswerAction, Card: "mcp-1", Choices: []string{"approve", "reject"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			id := c.card.Card
			page := map[string]any{
				"origin":     map[string]any{"host": "cursor", "title": "the plan"},
				"delegation": map[string]any{id: map[string]any{"delegable": true, "token": token}},
			}
			if c.ask != nil {
				page["asks"] = []map[string]any{c.ask}
			}
			if c.it != nil {
				page["interactions"] = []map[string]any{c.it}
			}
			c.card.Conversation, c.card.Token = conv, token // alloc: a variable, no value on this line
			got := commandLines(printed(c.host, conv, page))
			want, ok := node.AnswerCommands(c.card)
			if !ok || len(got) == 0 || strings.Join(got, "\n") != strings.Join(want, "\n") {
				t.Fatalf("commands:\n got %q\nwant %q (ok %v)", got, want, ok)
			}
		})
	}
}
