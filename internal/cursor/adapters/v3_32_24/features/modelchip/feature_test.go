package modelchip

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/shortcode"
)

const installedRenderer = "/Applications/Cursor.app/Contents/Resources/app/" + RendererRel

func nodeOrSkip(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the renderer snippet check runs where it is")
	}
	return bin
}

func runNode(t *testing.T, stdin []byte, dir string, args ...string) []byte {
	t.Helper()
	bin := nodeOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node %v: %v\n%s", args, err, stderr.String())
	}
	return out
}

func abs(t *testing.T, parts ...string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func fragment(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "renderer-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func writeFile(t *testing.T, dir, name string, body []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- feature table and transform ----

func TestModelChipFeatureTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "renderer-3.32.25.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))
	f := Feature()
	if f.Name != "molten-model-chip" || len(f.Files) != 0 || len(f.NewFiles) != 0 || f.Bind != nil || !f.MissUnsupported {
		t.Fatalf("feature %+v", f)
	}
	if !reflect.DeepEqual(f.Requires, []string{"molten-shortcode"}) {
		t.Fatalf("requires %v", f.Requires)
	}
	if got := f.FilesFor("3.32.25"); !reflect.DeepEqual(got, []string{"molten/dist/renderer/assets/startup-shared-BuUzcSEv.js"}) {
		t.Fatalf("3.32.25 files %v", got)
	}
	for _, v := range []string{"3.32.24", "3.23.12", "3.32.26", ""} {
		if got := f.FilesFor(v); len(got) != 0 {
			t.Fatalf("%q files %v", v, got)
		}
	}
	if got := f.Builds["3.32.25"][RendererRel]; got != want || len(got) != 64 || !strings.HasPrefix(got, "74438310b90b7a11") {
		t.Fatalf("pinned hash %q", got)
	}
	if len(f.Builds) != 1 {
		t.Fatalf("builds %v", f.Builds)
	}

	frag := fragment(t)
	if n := f.Anchor(RendererRel, frag); n != 1 {
		t.Fatalf("anchor count %d", n)
	}
	if n := f.Anchor(RendererRel, append(append([]byte{}, frag...), frag...)); n != 2 {
		t.Fatalf("doubled anchors %d", n)
	}
	if n := f.Anchor("molten/dist/engine/engine.cjs", frag); n != 0 {
		t.Fatalf("other file %d", n)
	}
	for _, a := range append(append([]string{}, Entries...), Defs...) {
		if bytes.Count(frag, []byte(a)) != 1 {
			t.Fatalf("fragment holds %q %d times", a, bytes.Count(frag, []byte(a)))
		}
		gone := bytes.Replace(frag, []byte(a), []byte("/*gone*/"), 1)
		if n := f.Anchor(RendererRel, gone); n != 0 {
			t.Errorf("without %q: %d", a, n)
		}
		// One missing wins over another repeated: unsupported, not failed.
		twice := append(append([]byte{}, gone...), gone...)
		if n := f.Anchor(RendererRel, twice); n != 0 {
			t.Errorf("without %q, others twice: %d", a, n)
		}
	}

	a, err := f.Transform(RendererRel, frag)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Transform(RendererRel, frag)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatal("transform is not deterministic")
	}
	snippet, err := Snippet()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(a, snippet) || !bytes.HasPrefix(snippet, []byte("var __tetherShortcode=")) || !bytes.HasSuffix(snippet, []byte(";\n")) {
		t.Fatalf("snippet is not the head of the file:\n%.200s", a)
	}
	if n := bytes.Count(a, []byte(Call)); n != 3 {
		t.Fatalf("entry calls %d", n)
	}
	for _, e := range Entries {
		if !bytes.Contains(a, []byte(e+Call)) {
			t.Errorf("%q is not armed", e)
		}
	}
	back := bytes.ReplaceAll(bytes.TrimPrefix(a, snippet), []byte(Call), nil)
	if !bytes.Equal(back, frag) {
		t.Fatal("transform changed more than the head and the three entries")
	}
	if _, err := f.Transform(RendererRel, bytes.Replace(frag, []byte(Entries[1]), nil, 1)); err == nil {
		t.Fatal("missing entry transformed")
	}
	if _, err := f.Transform(RendererRel, append(append([]byte{}, frag...), frag...)); err == nil {
		t.Fatal("repeated anchors transformed")
	}
	if _, err := f.Transform("molten/dist/engine/engine.cjs", frag); err == nil {
		t.Fatal("unexpected file transformed")
	}
}

// ---- renderer snippet behavior ----

type selectCall struct {
	Sel   map[string]any `json:"sel"`
	SID   any            `json:"sid"`
	Where string         `json:"where"`
	Args  int            `json:"args"`
}

type stepOut struct {
	Result     any          `json:"result"`
	Same       bool         `json:"same"`
	Untouched  bool         `json:"untouched"`
	Selects    []selectCall `json:"selects"`
	ModelCalls int          `json:"modelCalls"`
}

type rstep struct {
	Input  any    `json:"input"`
	Models string `json:"models,omitempty"`
	Select string `json:"select,omitempty"`
}

func doc(paragraphs ...[]any) string {
	content := []any{}
	for _, p := range paragraphs {
		content = append(content, map[string]any{"type": "paragraph", "content": p})
	}
	b, _ := json.Marshal(map[string]any{"type": "doc", "content": content})
	return string(b)
}

func textNode(s string) map[string]any { return map[string]any{"type": "text", "text": s} }

func richOf(text string) string { return doc([]any{textNode(text)}) }

// in is the shape FW and $Bn receive: the composer's submission.
func in(sid any, text string) map[string]any {
	return map[string]any{
		"sessionId": sid, "text": text, "richText": richOf(text), "mode": "agent",
		"images": []any{}, "messageId": "m1", "target": map[string]any{"hostId": "local"},
	}
}

func runBefore(t *testing.T, steps []rstep) []stepOut {
	t.Helper()
	snippet, err := Snippet()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sp := writeFile(t, dir, "snippet.js", snippet)
	prog, err := json.Marshal(map[string]any{"steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	picker := abs(t, "..", "shortcode", "testdata", "picker-models.json")
	out := runNode(t, prog, dir, abs(t, "testdata", "drive.cjs"), sp, picker)
	var res struct {
		Keys  []string  `json:"keys"`
		Steps []stepOut `json:"steps"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if !reflect.DeepEqual(res.Keys, []string{"before"}) {
		t.Errorf("snippet exports %v", res.Keys)
	}
	if len(res.Steps) != len(steps) {
		t.Fatalf("got %d results for %d steps", len(res.Steps), len(steps))
	}
	for i, s := range res.Steps {
		if !s.Untouched {
			t.Errorf("step %d: caller's input was mutated", i)
		}
	}
	return res.Steps
}

func wantUnchanged(t *testing.T, name string, s stepOut) {
	t.Helper()
	if !s.Same || len(s.Selects) != 0 {
		t.Errorf("%s: same %v selects %+v result %v", name, s.Same, s.Selects, s.Result)
	}
}

// wantPicked: the window's select ran once and the submission went on as
// the caller's own object, code and all; the engine strips it.
func wantPicked(t *testing.T, name string, s stepOut, sid any, id string, params map[string]any) {
	t.Helper()
	if !s.Same || len(s.Selects) != 1 {
		t.Fatalf("%s: same %v selects %+v", name, s.Same, s.Selects)
	}
	c := s.Selects[0]
	if c.Args != 3 || !reflect.DeepEqual(c.SID, sid) || c.Where != "local" {
		t.Errorf("%s: select args %d sid %v where %q", name, c.Args, c.SID, c.Where)
	}
	if want := map[string]any{"id": id, "params": params}; !reflect.DeepEqual(c.Sel, want) {
		t.Errorf("%s: selection %v, want %v", name, c.Sel, want)
	}
}

func TestRendererShortcode(t *testing.T) {
	nodeOrSkip(t)
	grok := map[string]any{"reasoning_effort": "xhigh", "fast": "true"}
	opus := map[string]any{"effort": "high"}

	t.Run("snippet", func(t *testing.T) {
		a, err := Snippet()
		if err != nil {
			t.Fatal(err)
		}
		b, err := Snippet()
		if err != nil || !bytes.Equal(a, b) {
			t.Fatal("snippet render drifted")
		}
		for _, bad := range []string{"__CORE__", "__FAMILIES__", "__SHARED__", "import.meta", "require(", "export "} {
			if bytes.Contains(a, []byte(bad)) {
				t.Errorf("snippet holds %q", bad)
			}
		}
		if m := regexp.MustCompile(`\b(kW|SW|uW|FW|hx|tW|Iy)\b`).Find(a); m != nil {
			t.Errorf("snippet names Cursor's minified %q", m)
		}
	})

	t.Run("applies", func(t *testing.T) {
		steer := map[string]any{"sessionId": "s3", "messageId": "m1", "text": "o55h 改用这个", "richText": richOf("o55h 改用这个"), "mode": "agent", "opening": false}
		res := runBefore(t, []rstep{
			{Input: in("s1", "g47xhf 看下日志")},
			{Input: in("s2", "o55h 你好"), Models: "array"},
			{Input: steer},
			{Input: in("s4", "approve g47xhf 发给他")},
		})
		wantPicked(t, "send", res[0], "s1", "grok-4.7", grok)
		wantPicked(t, "array catalog", res[1], "s2", "claude-opus-5-5", opus)
		wantPicked(t, "steer", res[2], "s3", "claude-opus-5-5", opus)
		wantPicked(t, "approve", res[3], "s4", "grok-4.7", grok)
	})

	t.Run("default-effort", func(t *testing.T) {
		res := runBefore(t, []rstep{{Input: in("s1", "g47 hi")}, {Input: in("s2", "a6 你好")}})
		wantPicked(t, "grok default", res[0], "s1", "grok-4.7", map[string]any{"reasoning_effort": "high", "fast": "false"})
		wantPicked(t, "no params", res[1], "s2", "gpt-6-astra", map[string]any{})
	})

	t.Run("new-session", func(t *testing.T) {
		res := runBefore(t, []rstep{{Input: in(nil, "o55h 新会话")}})
		wantPicked(t, "new", res[0], nil, "claude-opus-5-5", opus)
	})

	t.Run("left-alone", func(t *testing.T) {
		mention := in("s1", "g47xhf 看下")
		mention["richText"] = doc([]any{map[string]any{"type": "mention", "attrs": map[string]any{"id": "x"}}, textNode("g47xhf 看下")})
		broken := in("s1", "g47xhf 看下")
		broken["richText"] = "{not json"
		noSession := in("s1", "g47xhf 看下")
		delete(noSession, "sessionId")
		emptySession := in("", "g47xhf 看下")
		cases := []struct {
			name string
			step rstep
		}{
			{"code-only", rstep{Input: in("s1", "g47xhf")}},
			{"code-only-spaces", rstep{Input: in("s1", "  g47xhf  \n")}},
			{"not-in-catalog", rstep{Input: in("s1", "s3 bucket 怎么配")}},
			{"effort-mismatch", rstep{Input: in("s1", "a6h 你好")}},
			{"max-only", rstep{Input: in("s1", "o48 你好")}},
			{"needs-confirmation", rstep{Input: in("s1", "f52h 你好")}},
			{"hidden", rstep{Input: in("s1", "n4h 你好")}},
			{"migrated", rstep{Input: in("s1", "w1h 你好")}},
			{"variant-confirmation", rstep{Input: in("s1", "s55h 你好")}},
			{"admin-blocked", rstep{Input: in("s1", "s55xh 你好")}},
			{"richtext-mention", rstep{Input: mention}},
			{"richtext-broken", rstep{Input: broken}},
			{"cloud", rstep{Input: in("bc-0d1cbb47", "o55h 你好")}},
			{"models-throw", rstep{Input: in("s1", "o55h 你好"), Models: "throws"}},
			{"models-none", rstep{Input: in("s1", "o55h 你好"), Models: "none"}},
			{"select-throws", rstep{Input: in("s1", "o55h 你好"), Select: "throws"}},
			{"plain", rstep{Input: in("s1", "普通一句")}},
			{"no-session-field", rstep{Input: noSession}},
			{"empty-session", rstep{Input: emptySession}},
			{"text-not-string", rstep{Input: map[string]any{"sessionId": "s1", "text": 5}}},
		}
		steps := make([]rstep, len(cases))
		for i, c := range cases {
			steps[i] = c.step
		}
		res := runBefore(t, steps)
		for i, c := range cases {
			s := res[i]
			if c.name == "select-throws" {
				if !s.Same || len(s.Selects) != 1 {
					t.Errorf("%s: same %v selects %+v", c.name, s.Same, s.Selects)
				}
				continue
			}
			wantUnchanged(t, c.name, s)
		}
		for _, name := range []string{"plain", "cloud"} {
			for i, c := range cases {
				if c.name == name && res[i].ModelCalls != 0 {
					t.Errorf("%s read the catalog %d times", name, res[i].ModelCalls)
				}
			}
		}
	})

	t.Run("odd-input", func(t *testing.T) {
		res := runBefore(t, []rstep{{Input: nil}, {Input: "text"}})
		if res[0].Result != nil || len(res[0].Selects) != 0 || res[1].Result != "text" || len(res[1].Selects) != 0 {
			t.Fatalf("odd inputs %+v", res)
		}
	})

	t.Run("esm-syntax", func(t *testing.T) {
		dir := t.TempDir()
		body := append([]byte("!function(){}();\nconst __vite__mapDeps=0;\nimport{a as e,r as t,t as n}from\"./rolldown-runtime.js\";\n"), fragment(t)...)
		body = append(body, []byte("export{FW as a,SW as b};\n")...)
		out, err := Feature().Transform(RendererRel, body)
		if err != nil {
			t.Fatal(err)
		}
		p := writeFile(t, dir, "startup-shared.mjs", out)
		runNode(t, nil, dir, "--check", p)
	})

	t.Run("esm-wiring", func(t *testing.T) {
		dir := t.TempDir()
		picker, err := os.ReadFile(abs(t, "..", "shortcode", "testdata", "picker-models.json"))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "dep.mjs", []byte("export const a = 1;\n"))
		mod := "!function(){}();\nimport{a as dep}from\"./dep.mjs\";\n" +
			"const calls=[];let catalog=" + string(picker) + ";\n" +
			"function uW(e){return e.startsWith(`bc-`)?`cloud`:`local`}\n" +
			"function SW(e,t,n){calls.push([\"SW\",e,t,n])}\n" +
			"function kW(){return{fromCatalog:!0,picker:{models:catalog}}}\n" +
			"async function FW(e){calls.push([\"FW\",e.text,e.richText,e.sessionId]);return e.sessionId??`new`}\n" +
			"function $Bn(e){calls.push([\"$Bn\",e.text,e.sessionId]);return e.sessionId}\n" +
			"function eVn(e){calls.push([\"eVn\",e.text,e.sessionId]);return `injected`}\n" +
			"export{FW as f,$Bn as q,eVn as s,calls,dep};\n"
		out, err := Feature().Transform(RendererRel, []byte(mod))
		if err != nil {
			t.Fatal(err)
		}
		writeFile(t, dir, "bundle.mjs", out)
		runner := "import{f,q,s,calls}from\"./bundle.mjs\";\n" +
			"const rich=t=>JSON.stringify({content:[{content:[{text:t,type:\"text\"}],type:\"paragraph\"}],type:\"doc\"});\n" +
			"await f({sessionId:null,text:\"o55h 你好\",richText:rich(\"o55h 你好\")});\n" +
			"q({sessionId:\"s1\",text:\"g47xhf 排队\",richText:rich(\"g47xhf 排队\")});\n" +
			"s({sessionId:\"s1\",text:\"o55h 插话\",richText:rich(\"o55h 插话\")});\n" +
			"await f({sessionId:\"bc-1\",text:\"o55h 云端\",richText:rich(\"o55h 云端\")});\n" +
			"process.stdout.write(JSON.stringify(calls));\n"
		rp := writeFile(t, dir, "run.mjs", []byte(runner))
		got := runNode(t, nil, dir, rp)
		var calls []any
		if err := json.Unmarshal(got, &calls); err != nil {
			t.Fatalf("%v\n%s", err, got)
		}
		opusSel := map[string]any{"id": "claude-opus-5-5", "params": opus}
		grokSel := map[string]any{"id": "grok-4.7", "params": grok}
		want := []any{
			[]any{"SW", opusSel, nil, "local"},
			[]any{"FW", "o55h 你好", richOf("o55h 你好"), nil},
			[]any{"SW", grokSel, "s1", "local"},
			[]any{"$Bn", "g47xhf 排队", "s1"},
			[]any{"SW", opusSel, "s1", "local"},
			[]any{"eVn", "o55h 插话", "s1"},
			[]any{"FW", "o55h 云端", richOf("o55h 云端"), "bc-1"},
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("calls:\n got %v\nwant %v", calls, want)
		}
	})
}

// TestRendererThenEngine runs both points on one submission: the code is
// stripped once, and a word after it that looks like a code stays text.
func TestRendererThenEngine(t *testing.T) {
	nodeOrSkip(t)
	snippet, err := Snippet()
	if err != nil {
		t.Fatal(err)
	}
	script, err := shortcode.Script()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	sp := writeFile(t, dir, "snippet.js", snippet)
	ep := writeFile(t, dir, "tether-shortcode.cjs", script)
	base := map[string]any{"id": "claude-sonnet-4-5", "params": []any{map[string]any{"id": "effort", "value": "medium"}}, "maxMode": false}
	steps := []rstep{
		{Input: in("s1", "o55h a6 和 o55 哪个好")},
		{Input: in("s1", "继续")},
		{Input: in("s2", "approve g47xhf o55 发给他")},
	}
	prog, err := json.Marshal(map[string]any{"base": base, "steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	picker := abs(t, "..", "shortcode", "testdata", "picker-models.json")
	out := runNode(t, prog, dir, abs(t, "testdata", "chain.cjs"), sp, ep, picker)
	var got []map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if len(got) != len(steps) {
		t.Fatalf("got %d sends for %d steps", len(got), len(steps))
	}
	opus := map[string]any{"id": "claude-opus-5-5", "params": []any{map[string]any{"id": "effort", "value": "high"}}, "maxMode": false}
	grok := map[string]any{"id": "grok-4.7", "params": []any{map[string]any{"id": "reasoning_effort", "value": "xhigh"}, map[string]any{"id": "fast", "value": "true"}}, "maxMode": false}
	want := []struct {
		text  string
		model map[string]any
	}{
		{"a6 和 o55 哪个好", opus},
		{"继续", opus},
		{"approve o55 发给他", grok},
	}
	for i, w := range want {
		if got[i]["text"] != w.text || got[i]["richText"] != richOf(w.text) {
			t.Errorf("send %d: text %q richText %v, want %q", i, got[i]["text"], got[i]["richText"], w.text)
		}
		if !reflect.DeepEqual(got[i]["model"], w.model) {
			t.Errorf("send %d: model %v, want %v", i, got[i]["model"], w.model)
		}
	}
}

// TestInstalledRenderer reads the local Cursor install only: the pinned
// hash, every anchor once, and the rewritten bundle still parses as ESM.
func TestInstalledRenderer(t *testing.T) {
	body, err := os.ReadFile(installedRenderer)
	if err != nil {
		t.Skip("Cursor 3.32.25 renderer is not installed here")
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != rendererHash {
		t.Skipf("installed renderer is another build or already patched: %s", got)
	}
	for _, a := range append(append([]string{}, Entries...), Defs...) {
		if n := bytes.Count(body, []byte(a)); n != 1 {
			t.Errorf("%q appears %d times", a, n)
		}
	}
	if bytes.Contains(body, []byte("__tetherShortcode")) {
		t.Fatal("bundle already names the snippet")
	}
	f := Feature()
	if n := f.Anchor(RendererRel, body); n != 1 {
		t.Fatalf("anchor count %d", n)
	}
	out, err := f.Transform(RendererRel, body)
	if err != nil {
		t.Fatal(err)
	}
	if n := bytes.Count(out, []byte(Call)); n != 3 {
		t.Fatalf("calls %d", n)
	}
	dir := t.TempDir()
	p := writeFile(t, dir, "startup-shared.mjs", out)
	runNode(t, nil, dir, "--check", p)
}
