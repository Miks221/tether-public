package shortcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/moltenlogin"
	"github.com/Miks221/tether-public/web"
)

const installedEngine = "/Applications/Cursor.app/Contents/Resources/app/molten/dist/engine/engine.cjs"

func abs(t *testing.T, parts ...string) string {
	t.Helper()
	p, err := filepath.Abs(filepath.Join(parts...))
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func nodeOrSkip(t *testing.T) string {
	t.Helper()
	bin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the engine script check runs where it is")
	}
	return bin
}

func writeScript(t *testing.T) string {
	t.Helper()
	script, err := Script()
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "tether-shortcode.cjs")
	if err := os.WriteFile(p, script, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func runNode(t *testing.T, stdin []byte, args ...string) []byte {
	t.Helper()
	bin := nodeOrSkip(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node %v: %v\n%s", args, err, stderr.String())
	}
	return out
}

func TestShortcodeCoreFence(t *testing.T) {
	src, err := web.ReadApp("shortcode.js")
	if err != nil {
		t.Fatal(err)
	}
	core, err := Core(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"import", "fetch", "import.meta", "export ", "loadFamilies"} {
		if strings.Contains(core, bad) {
			t.Errorf("core holds %q", bad)
		}
	}
	for _, need := range []string{"function compile(", "function parseAt(", "function lookup(", "function resolve(", "function useFamilies("} {
		if !strings.Contains(core, need) {
			t.Errorf("core lacks %q", need)
		}
	}
	whole := string(src)
	if i := strings.Index(whole, "export async function loadFamilies"); i < 0 || i < strings.Index(whole, coreEnd) {
		t.Fatal("loadFamilies is not after the fence")
	}
	fence := func(body string) []byte { return []byte(coreBegin + "\n" + body + "\n" + coreEnd + "\n") }
	for name, in := range map[string][]byte{
		"missing":   []byte("function resolve() {}\n"),
		"twice":     append(fence("a"), fence("b")...),
		"reversed":  []byte(coreEnd + "\n" + coreBegin + "\n"),
		"import":    fence(`import { x } from "./y.js";`),
		"fetch":     fence(`const r = await fetch(u);`),
		"meta":      fence(`const u = import.meta.url;`),
		"default":   fence(`export default 1;`),
		"require":   fence(`const fs = require("node:fs");`),
		"dynimport": fence(`const m = await import("./x.js");`),
	} {
		if _, err := Core(in); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	got, err := Core(fence("export function parse(text) {}\nexport const X = 1;"))
	if err != nil || strings.Contains(got, "export") || !strings.Contains(got, "function parse(text) {}") {
		t.Fatalf("export strip: %q %v", got, err)
	}

	script, err := Script()
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"__CORE__", "__FAMILIES__", "import.meta", "export "} {
		if bytes.Contains(script, []byte(bad)) {
			t.Errorf("script holds %q", bad)
		}
	}
	again, err := Script()
	if err != nil || !bytes.Equal(script, again) {
		t.Fatal("script render drifted")
	}

	vectors := abs(t, "..", "..", "..", "..", "..", "shortcode", "testdata", "vectors.json")
	out := runNode(t, nil, abs(t, "testdata", "vectors.cjs"), writeScript(t), vectors)
	var got2 []vecCase
	if err := json.Unmarshal(out, &got2); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(vectors)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name string  `json:"name"`
			Want vecWant `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(got2) != len(doc.Cases) || len(got2) == 0 {
		t.Fatalf("node returned %d cases, file has %d", len(got2), len(doc.Cases))
	}
	for i, c := range doc.Cases {
		g := got2[i]
		if g.Name != c.Name {
			t.Fatalf("case %d is %s, want %s", i, g.Name, c.Name)
		}
		w := c.Want
		if g.Applies != w.Applies || g.Text != w.Text || g.Model != w.Model || g.Effort != w.Effort ||
			g.EffortParam != w.EffortParam || !reflect.DeepEqual(g.Fast, w.Fast) || !reflect.DeepEqual(g.Code, w.Code) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.Name, g, w)
		}
		if w.Applies != (g.Choice != nil) {
			t.Errorf("%s choice %+v", c.Name, g.Choice)
		}
	}
}

type vecCode struct {
	Token   string `json:"token"`
	Family  string `json:"family"`
	Version string `json:"version"`
	Effort  string `json:"effort"`
	Fast    bool   `json:"fast"`
}

type vecWant struct {
	Applies     bool     `json:"applies"`
	Text        string   `json:"text"`
	Model       string   `json:"model"`
	Effort      string   `json:"effort"`
	EffortParam string   `json:"effort_param"`
	Fast        *bool    `json:"fast"`
	Code        *vecCode `json:"code"`
}

type vecCase struct {
	Name string `json:"name"`
	vecWant
	Choice map[string]any `json:"choice"`
}

func TestFeatureTable(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "engine-3.32.25.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))
	f := Feature()
	if f.Name != "molten-shortcode" || len(f.Files) != 1 || f.Files[0] != moltenlogin.EngineRel {
		t.Fatalf("name %q files %v", f.Name, f.Files)
	}
	if got := f.Builds["3.32.25"][EngineRel]; got != want || len(got) != 64 {
		t.Fatalf("pinned hash %q", got)
	}
	if login := moltenlogin.Feature(); login.Builds["3.32.25"][moltenlogin.EngineRel] != want {
		t.Fatal("molten-login pins a different 3.32.25 engine")
	}
	if _, ok := f.Builds["3.32.24"]; ok {
		t.Fatal("3.32.24 must not carry the 3.32.25 engine hash")
	}
	if !f.MissUnsupported || f.Bind != nil {
		t.Fatalf("miss %v bind %v", f.MissUnsupported, f.Bind != nil)
	}
	if len(f.NewFiles) != 1 || f.NewFiles[0].Rel != ScriptRel || f.NewFiles[0].Mode != 0o600 {
		t.Fatalf("script file %+v", f.NewFiles)
	}
	snippet, err := os.ReadFile(filepath.Join("testdata", "engine-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Anchor(EngineRel, snippet) != 1 || f.Anchor(EngineRel, append(snippet, snippet...)) != 2 || f.Anchor(ScriptRel, snippet) != 0 {
		t.Fatal("anchor count")
	}
	a, err := f.Transform(EngineRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Transform(EngineRel, snippet)
	if err != nil || !bytes.Equal(a, b) {
		t.Fatal("transform is not deterministic")
	}
	if bytes.Count(a, []byte(Anchor)) != 1 || bytes.Count(a, []byte(`require("./tether-shortcode.cjs").wrap(r,e)`)) != 1 {
		t.Fatalf("patched:\n%s", a)
	}
	if !bytes.Equal(bytes.Replace(a, []byte(armed), []byte(Anchor), 1), snippet) {
		t.Fatal("transform changed more than the anchor")
	}
	if _, err := f.Transform(EngineRel, []byte("no anchor here")); err == nil {
		t.Fatal("missing anchor transformed")
	}
	if _, err := f.Transform("molten/dist/engine/other.cjs", nil); err == nil {
		t.Fatal("unexpected file transformed")
	}
	script, err := f.Transform(ScriptRel, nil)
	if err != nil || !bytes.Contains(script, []byte("module.exports")) {
		t.Fatalf("script %v", err)
	}
}

// The inserted statement must leave e alone when the script is missing or
// throws while loading.
func TestEngineShortcodeRequireFails(t *testing.T) {
	bin := nodeOrSkip(t)
	snippet, err := os.ReadFile(filepath.Join("testdata", "engine-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	patched, err := patchEngine(snippet)
	if err != nil {
		t.Fatal(err)
	}
	harness := "\"use strict\";\nfunction Ye(){}\nfunction SR(){}\nfunction ht(r,e){return e}\n" + string(patched) +
		"\nconst e={handlers:{send:{trust:\"window\",run:async x=>x}}};\nconst out=sk({edge:\"interactions\"},e);\n" +
		"process.stdout.write(String(Object.keys(out.handlers).join()===\"send\"&&out.handlers.send.trust===\"window\"));\n"
	for _, script := range []string{"", "throw new Error(\"load\");\n"} {
		dir := t.TempDir()
		if script != "" {
			if err := os.WriteFile(filepath.Join(dir, "tether-shortcode.cjs"), []byte(script), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		p := filepath.Join(dir, "engine.cjs")
		if err := os.WriteFile(p, []byte(harness), 0o600); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command(bin, p).CombinedOutput()
		if err != nil || string(out) != "true" {
			t.Fatalf("script %q: %v %s", script, err, out)
		}
	}
}

func TestInstalledEngine(t *testing.T) {
	body, err := os.ReadFile(installedEngine)
	if err != nil {
		t.Skip("Cursor is not installed here")
	}
	sum := sha256.Sum256(body)
	if got := hex.EncodeToString(sum[:]); got != engineHash {
		t.Skipf("installed engine is another build or already patched: %s", got)
	}
	if n := Feature().Anchor(EngineRel, body); n != 1 {
		t.Fatalf("anchor count %d", n)
	}
}

// ---- engine script behavior ----

type model struct {
	ID      string  `json:"id"`
	Params  []param `json:"params"`
	MaxMode *bool   `json:"maxMode"`
}

type param struct {
	ID    string `json:"id"`
	Value string `json:"value"`
}

type step struct {
	Method  string         `json:"method"`
	Input   map[string]any `json:"input"`
	Returns any            `json:"returns,omitempty"`
}

type received struct {
	Method string         `json:"method"`
	Input  map[string]any `json:"input"`
	Rest   int            `json:"rest"`
}

type engineOut struct {
	Got     []received `json:"got"`
	Results []struct {
		Result         any  `json:"result"`
		InputUntouched bool `json:"inputUntouched"`
	} `json:"results"`
	Checks       map[string]bool `json:"checks"`
	CatalogCalls int             `json:"catalogCalls"`
}

var baseModel = map[string]any{"id": "claude-sonnet-4-5", "params": []any{map[string]any{"id": "effort", "value": "medium"}}, "maxMode": false}
var pickedModel = map[string]any{"id": "claude-opus-5-5", "params": []any{map[string]any{"id": "effort", "value": "low"}}, "maxMode": false}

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

func input(sid any, text string, m any) map[string]any {
	return map[string]any{
		"sessionId": sid, "hostId": "local", "text": text, "richText": richOf(text),
		"mode": "agent", "model": m, "images": []any{},
	}
}

func steerInput(sid, text string) map[string]any {
	return map[string]any{"sessionId": sid, "messageId": "m1", "text": text, "richText": richOf(text), "mode": "agent"}
}

func runEngine(t *testing.T, catalog string, steps []step) engineOut {
	t.Helper()
	prog, err := json.Marshal(map[string]any{"catalog": catalog, "steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	out := runNode(t, prog, abs(t, "testdata", "drive.cjs"), writeScript(t), abs(t, "testdata", "picker-models.json"))
	var res engineOut
	if err := json.Unmarshal(out, &res); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for name, ok := range res.Checks {
		if !ok {
			t.Errorf("shape check %s failed", name)
		}
	}
	if len(res.Got) != len(steps) || len(res.Results) != len(steps) {
		t.Fatalf("got %d calls, %d results for %d steps", len(res.Got), len(res.Results), len(steps))
	}
	for i, r := range res.Results {
		if !r.InputUntouched {
			t.Errorf("step %d: caller's input was mutated", i)
		}
		if res.Got[i].Method != steps[i].Method || res.Got[i].Rest != 1 {
			t.Errorf("step %d: %s rest %d", i, res.Got[i].Method, res.Got[i].Rest)
		}
	}
	return res
}

func modelOf(t *testing.T, in map[string]any) model {
	t.Helper()
	raw, ok := in["model"]
	if !ok {
		t.Fatal("no model field")
	}
	b, _ := json.Marshal(raw)
	var m model
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func wantModel(t *testing.T, in map[string]any, id string, params ...string) {
	t.Helper()
	m := modelOf(t, in)
	var ps []param
	for i := 0; i+1 < len(params); i += 2 {
		ps = append(ps, param{params[i], params[i+1]})
	}
	if m.ID != id || m.MaxMode == nil || *m.MaxMode || fmt.Sprint(m.Params) != fmt.Sprint(ps) {
		t.Errorf("model %s %v (maxMode set %v), want %s %v", m.ID, m.Params, m.MaxMode != nil, id, ps)
	}
}

func wantSame(t *testing.T, got received, sent map[string]any) {
	t.Helper()
	if !reflect.DeepEqual(roundTrip(t, got.Input), roundTrip(t, sent)) {
		t.Errorf("input changed:\n got %v\nsent %v", got.Input, sent)
	}
}

func roundTrip(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func wantText(t *testing.T, got received, text string) {
	t.Helper()
	if got.Input["text"] != text {
		t.Errorf("text %q, want %q", got.Input["text"], text)
	}
	if got.Input["richText"] != richOf(text) {
		t.Errorf("richText %v, want %s", got.Input["richText"], richOf(text))
	}
}

func TestEngineShortcodeSend(t *testing.T) {
	nodeOrSkip(t)
	t.Run("full", func(t *testing.T) {
		in := input("s1", "g47xhf 看下日志", baseModel)
		res := runEngine(t, "", []step{{Method: "send", Input: in}})
		got := res.Got[0]
		wantText(t, got, "看下日志")
		wantModel(t, got.Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
		if got.Input["mode"] != "agent" || got.Input["hostId"] != "local" || got.Input["sessionId"] != "s1" {
			t.Errorf("other fields %v", got.Input)
		}
		if res.Results[0].Result != "s1" {
			t.Errorf("result %v", res.Results[0].Result)
		}
		arr := runEngine(t, "array", []step{{Method: "send", Input: in}})
		wantModel(t, arr.Got[0].Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
	})
	t.Run("default-effort", func(t *testing.T) {
		res := runEngine(t, "", []step{
			{Method: "send", Input: input("s1", "g47 hi", baseModel)},
			{Method: "send", Input: input("s2", "g46f hi", baseModel)},
		})
		wantModel(t, res.Got[0].Input, "grok-4.7", "reasoning_effort", "high", "fast", "false")
		wantModel(t, res.Got[1].Input, "grok-4.6", "effort", "high", "speed", "true")
	})
	t.Run("no-model", func(t *testing.T) {
		in := input("s1", "s3 bucket 怎么配", baseModel)
		res := runEngine(t, "", []step{{Method: "send", Input: in}})
		wantSame(t, res.Got[0], in)
	})
	t.Run("no-effort", func(t *testing.T) {
		steps := []step{
			{Method: "send", Input: input("s1", "a6h 你好", baseModel)},
			{Method: "send", Input: input("s2", "o55xh 你好", baseModel)},
			{Method: "send", Input: input("s3", "o48 你好", baseModel)},
			{Method: "send", Input: input("s4", "g46xhf 你好", baseModel)},
			{Method: "send", Input: input("s5", "a6 你好", baseModel)},
		}
		res := runEngine(t, "", steps)
		for i := 0; i < 4; i++ {
			wantSame(t, res.Got[i], steps[i].Input)
		}
		wantText(t, res.Got[4], "你好")
		wantModel(t, res.Got[4].Input, "gpt-6-astra")
	})
	t.Run("enqueue", func(t *testing.T) {
		res := runEngine(t, "", []step{{Method: "enqueue", Input: input("s1", "o55h 接着做", baseModel)}})
		wantText(t, res.Got[0], "接着做")
		wantModel(t, res.Got[0].Input, "claude-opus-5-5", "effort", "high")
	})
	t.Run("code-only", func(t *testing.T) {
		steps := []step{
			{Method: "send", Input: input("s1", "g47xhf", baseModel)},
			{Method: "send", Input: input("s1", "  g47xhf  \n", baseModel)},
			{Method: "send", Input: input("s1", "approve g47xhf ", baseModel)},
		}
		res := runEngine(t, "", steps)
		wantSame(t, res.Got[0], steps[0].Input)
		wantSame(t, res.Got[1], steps[1].Input)
		// approve stays: the text is not empty, same as the phone.
		wantText(t, res.Got[2], "approve ")
	})
	t.Run("approve", func(t *testing.T) {
		res := runEngine(t, "", []step{
			{Method: "send", Input: input("s1", "approve g47xhf 发给他", baseModel)},
			{Method: "send", Input: input("s2", "g47xhf approve", baseModel)},
			{Method: "send", Input: input("s3", "APPROVE o55h 发给他", baseModel)},
		})
		wantText(t, res.Got[0], "approve 发给他")
		wantModel(t, res.Got[0].Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
		wantText(t, res.Got[1], "approve")
		wantModel(t, res.Got[1].Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
		wantText(t, res.Got[2], "APPROVE 发给他")
	})
	t.Run("richtext-mismatch", func(t *testing.T) {
		mention := input("s1", "g47xhf 看下", baseModel)
		mention["richText"] = doc([]any{map[string]any{"type": "mention", "attrs": map[string]any{"id": "x"}}, textNode("g47xhf 看下")})
		broken := input("s2", "g47xhf 看下", baseModel)
		broken["richText"] = "{not json"
		multi := input("s3", "g47xhf 看下", baseModel)
		multi["richText"] = doc([]any{textNode("别的")}, []any{textNode("g47xhf 看下")})
		other := input("s4", "g47xhf 看下", baseModel)
		other["richText"] = richOf("g47x 看下")
		nonDoc := input("s5", "g47xhf 看下", baseModel)
		nonDoc["richText"] = `"g47xhf 看下"`
		steps := []step{{Method: "send", Input: mention}, {Method: "send", Input: broken}, {Method: "send", Input: multi}, {Method: "send", Input: other}, {Method: "send", Input: nonDoc}}
		res := runEngine(t, "", steps)
		for i := range steps {
			wantSame(t, res.Got[i], steps[i].Input)
		}
	})
	t.Run("richtext-absent", func(t *testing.T) {
		empty := input("s1", "g47xhf 看下", baseModel)
		empty["richText"] = ""
		missing := input("s2", "o55h 看下", baseModel)
		delete(missing, "richText")
		null := input("s3", "o55h 看下", baseModel)
		null["richText"] = nil
		tail := input("s4", "g47xhf 看下", baseModel)
		tail["richText"] = doc([]any{textNode("g47xhf 看下"), map[string]any{"type": "hardBreak"}, textNode("第二行")})
		res := runEngine(t, "", []step{{Method: "send", Input: empty}, {Method: "send", Input: missing}, {Method: "send", Input: null}, {Method: "send", Input: tail}})
		if res.Got[0].Input["text"] != "看下" || res.Got[0].Input["richText"] != "" {
			t.Errorf("empty richText: %v", res.Got[0].Input)
		}
		wantModel(t, res.Got[0].Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
		if _, ok := res.Got[1].Input["richText"]; ok || res.Got[1].Input["text"] != "看下" {
			t.Errorf("missing richText: %v", res.Got[1].Input)
		}
		if v, ok := res.Got[2].Input["richText"]; !ok || v != nil || res.Got[2].Input["text"] != "看下" {
			t.Errorf("null richText: %v", res.Got[2].Input)
		}
		if res.Got[3].Input["richText"] != doc([]any{textNode("看下"), map[string]any{"type": "hardBreak"}, textNode("第二行")}) {
			t.Errorf("rest of the paragraph: %v", res.Got[3].Input["richText"])
		}
	})
	t.Run("catalog-throws", func(t *testing.T) {
		in := input("s1", "g47xhf 看下日志", baseModel)
		res := runEngine(t, "throws", []step{{Method: "send", Input: in}, {Method: "enqueue", Input: input("s1", "普通", baseModel)}})
		wantSame(t, res.Got[0], in)
		if res.Results[0].Result != "s1" || res.CatalogCalls != 1 {
			t.Errorf("result %v calls %d", res.Results[0].Result, res.CatalogCalls)
		}
	})
	t.Run("catalog-hangs", func(t *testing.T) {
		in := input("s1", "g47xhf 看下日志", baseModel)
		res := runEngine(t, "hangs", []step{{Method: "send", Input: in}})
		wantSame(t, res.Got[0], in)
	})
	t.Run("not-offered", func(t *testing.T) {
		steps := []step{
			{Method: "send", Input: input("s1", "f52h 你好", baseModel)},
			{Method: "send", Input: input("s2", "n4h 你好", baseModel)},
			{Method: "send", Input: input("s3", "w1h 你好", baseModel)},
			{Method: "send", Input: input("s4", "s55h 你好", baseModel)},
			{Method: "send", Input: input("s5", "s55xh 你好", baseModel)},
			{Method: "send", Input: input("s6", "s55l 你好", baseModel)},
		}
		res := runEngine(t, "", steps)
		for i := 0; i < 5; i++ {
			wantSame(t, res.Got[i], steps[i].Input)
		}
		wantText(t, res.Got[5], "你好")
		wantModel(t, res.Got[5].Input, "claude-sonnet-5-5", "effort", "low")
	})
	t.Run("cloud", func(t *testing.T) {
		in := input("bc-1", "o55h 云端", nil)
		steer := steerInput("bc-1", "o55h 插话")
		res := runEngine(t, "", []step{
			{Method: "send", Input: in},
			{Method: "steer", Input: steer},
			{Method: "send", Input: input("bc-1", "之后", nil)},
		})
		wantSame(t, res.Got[0], in)
		wantSame(t, res.Got[1], steer)
		if m, ok := res.Got[2].Input["model"]; !ok || m != nil {
			t.Errorf("cloud session gained a model: %v", res.Got[2].Input)
		}
	})
	t.Run("own-line", func(t *testing.T) {
		brk := input("s1", "g47xhf\n看下日志", baseModel)
		brk["richText"] = doc([]any{textNode("g47xhf"), map[string]any{"type": "hardBreak"}, textNode("看下日志")})
		paras := input("s2", "approve o55h  \n发给他", baseModel)
		paras["richText"] = doc([]any{textNode("approve o55h  ")}, []any{textNode("发给他")})
		blank := input("s3", "g47xhf\n\n看下", baseModel)
		blank["richText"] = doc([]any{textNode("g47xhf")}, []any{}, []any{textNode("看下")})
		res := runEngine(t, "", []step{{Method: "send", Input: brk}, {Method: "send", Input: paras}, {Method: "send", Input: blank}})
		if res.Got[0].Input["text"] != "看下日志" || res.Got[0].Input["richText"] != richOf("看下日志") {
			t.Errorf("hard break: %v", res.Got[0].Input)
		}
		wantModel(t, res.Got[0].Input, "grok-4.7", "reasoning_effort", "xhigh", "fast", "true")
		if res.Got[1].Input["text"] != "approve 发给他" || res.Got[1].Input["richText"] != richOf("approve 发给他") {
			t.Errorf("paragraphs: %v", res.Got[1].Input)
		}
		wantModel(t, res.Got[1].Input, "claude-opus-5-5", "effort", "high")
		wantSame(t, res.Got[2], blank)
	})
	t.Run("plain-skips-catalog", func(t *testing.T) {
		res := runEngine(t, "", []step{{Method: "send", Input: input("s1", "普通一句", baseModel)}})
		if res.CatalogCalls != 0 {
			t.Errorf("catalog read %d times for a message without a code", res.CatalogCalls)
		}
	})
}

func TestEngineShortcodeSteer(t *testing.T) {
	nodeOrSkip(t)
	steer := steerInput("s1", "o55h 改用这个")
	plain := steerInput("s1", "再看看")
	res := runEngine(t, "", []step{
		{Method: "send", Input: input("s1", "第一句", baseModel)},
		{Method: "steer", Input: steer, Returns: "injected"},
		{Method: "steer", Input: plain, Returns: "injected"},
		{Method: "send", Input: input("s1", "下一句", baseModel)},
		{Method: "steer", Input: steerInput("s2", "o55h 改")},
		{Method: "send", Input: input("s2", "之后", baseModel)},
	})
	wantText(t, res.Got[0], "第一句")
	wantText(t, res.Got[1], "改用这个")
	if _, ok := res.Got[1].Input["model"]; ok {
		t.Error("steer gained a model field")
	}
	if res.Got[1].Input["messageId"] != "m1" || res.Results[1].Result != "injected" {
		t.Errorf("steer %v result %v", res.Got[1].Input, res.Results[1].Result)
	}
	wantSame(t, res.Got[2], plain)
	wantModel(t, res.Got[3].Input, "claude-opus-5-5", "effort", "high")
	wantText(t, res.Got[4], "改")
	wantModel(t, res.Got[5].Input, "claude-sonnet-4-5", "effort", "medium")
}

func TestEngineShortcodeSticky(t *testing.T) {
	nodeOrSkip(t)
	grok := []string{"reasoning_effort", "xhigh", "fast", "true"}
	t.Run("next", func(t *testing.T) {
		res := runEngine(t, "", []step{
			{Method: "send", Input: input("s1", "g47xhf 第一句", baseModel)},
			{Method: "send", Input: input("s1", "第二句", baseModel)},
			{Method: "enqueue", Input: input("s1", "排队", baseModel)},
			{Method: "send", Input: input("s1", "o55h 换", baseModel)},
			{Method: "send", Input: input("s1", "再一句", baseModel)},
		})
		for i := 0; i < 3; i++ {
			wantModel(t, res.Got[i].Input, "grok-4.7", grok...)
		}
		wantText(t, res.Got[1], "第二句")
		wantModel(t, res.Got[4].Input, "claude-opus-5-5", "effort", "high")
	})
	t.Run("picker-change", func(t *testing.T) {
		res := runEngine(t, "", []step{
			{Method: "send", Input: input("s1", "g47xhf 第一句", baseModel)},
			{Method: "send", Input: input("s2", "g47xhf 别的会话", baseModel)},
			{Method: "send", Input: input("s1", "第二句", pickedModel)},
			{Method: "send", Input: input("s1", "第三句", baseModel)},
			{Method: "send", Input: input("s2", "还沿用", baseModel)},
			{Method: "send", Input: input("s3", "没写过短码", baseModel)},
		})
		wantModel(t, res.Got[2].Input, "claude-opus-5-5", "effort", "low")
		wantModel(t, res.Got[3].Input, "claude-sonnet-4-5", "effort", "medium")
		wantModel(t, res.Got[4].Input, "grok-4.7", grok...)
		wantModel(t, res.Got[5].Input, "claude-sonnet-4-5", "effort", "medium")
	})
	t.Run("new-session", func(t *testing.T) {
		res := runEngine(t, "", []step{
			{Method: "send", Input: input(nil, "g47xhf 新会话", baseModel), Returns: "s-new"},
			{Method: "send", Input: input("s-new", "继续", baseModel)},
			{Method: "send", Input: input(nil, "另一个新会话", baseModel), Returns: "s-other"},
		})
		wantModel(t, res.Got[0].Input, "grok-4.7", grok...)
		if res.Results[0].Result != "s-new" {
			t.Errorf("result %v", res.Results[0].Result)
		}
		wantModel(t, res.Got[1].Input, "grok-4.7", grok...)
		wantModel(t, res.Got[2].Input, "claude-sonnet-4-5", "effort", "medium")
	})
	t.Run("capacity", func(t *testing.T) {
		var steps []step
		for i := 0; i <= 200; i++ {
			steps = append(steps, step{Method: "send", Input: input(fmt.Sprintf("s%d", i), "g47xhf 开始", baseModel)})
		}
		steps = append(steps,
			step{Method: "send", Input: input("s0", "最早的", baseModel)},
			step{Method: "send", Input: input("s1", "第二早", baseModel)},
			step{Method: "send", Input: input("s200", "最新的", baseModel)},
		)
		res := runEngine(t, "", steps)
		n := len(steps)
		wantModel(t, res.Got[n-3].Input, "claude-sonnet-4-5", "effort", "medium")
		wantModel(t, res.Got[n-2].Input, "grok-4.7", grok...)
		wantModel(t, res.Got[n-1].Input, "grok-4.7", grok...)
	})
}
