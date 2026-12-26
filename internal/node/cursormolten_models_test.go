package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/shortcode"
)

func modelsAnswer(t *testing.T, out any) (map[string]any, []map[string]any, []byte) {
	t.Helper()
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	for _, m := range got["models"].([]any) {
		rows = append(rows, m.(map[string]any))
	}
	return got, rows, raw
}

func TestMoltenModelsFromDaemon(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	out, err := call(t, f.n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	got, rows, _ := modelsAnswer(t, out)
	if got["source"] != "molten" || got["conversation"] != "" || len(rows) != 2 {
		t.Fatalf("%v", got)
	}
	grok := rows[0]
	efforts := grok["efforts"].([]any)
	if grok["id"] != "grok-4.7" || grok["display"] != "Grok 4.7" || grok["max_only"] != nil ||
		len(efforts) != 2 || efforts[0] != "low" || efforts[1] != "high" ||
		grok["default_effort"] != "low" || grok["effort_param"] != "reasoning_effort" ||
		grok["fast"] != true || grok["default_fast"] != nil {
		t.Fatalf("grok %v", grok)
	}
	only := rows[1]
	if only["id"] != "max-only" || only["display"] != "max-only" || only["max_only"] != true ||
		len(only["efforts"].([]any)) != 0 || only["default_effort"] != "" {
		t.Fatalf("max-only %v", only)
	}
	if n := len(d.CallsTo(rpc.ListModels())); n != 1 {
		t.Fatalf("ListModels %d", n)
	}
}

func TestMoltenModelsForSession(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	out, err := call(t, f.n, "cursor.models", `{"id":"mol1"}`)
	if err != nil {
		t.Fatal(err)
	}
	got, rows, _ := modelsAnswer(t, out)
	if got["conversation"] != "mol1" || len(rows) != 2 {
		t.Fatalf("%v", got)
	}
}

// The answer is a catalog the shortcode resolver reads as it stands.
func TestMoltenModelsResolveShortcode(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "web", "app", "shortcode-families.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := shortcode.Load(data); err != nil {
		t.Fatal(err)
	}
	f, d := moltenReady(t)
	onGrokModels(d)
	out, err := call(t, f.n, "cursor.models", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	_, _, raw := modelsAnswer(t, out)
	var ans struct {
		Models []shortcode.Model `json:"models"`
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		t.Fatal(err)
	}
	r := shortcode.Resolve("g47hf hi", ans.Models)
	if !r.Applies || r.Model != "grok-4.7" || r.Effort != "high" || r.EffortParam != "reasoning_effort" || r.Fast == nil || !*r.Fast || r.Text != "hi" {
		t.Fatalf("%+v", r)
	}
	r = shortcode.Resolve("g47 hi", ans.Models)
	if !r.Applies || r.Effort != "low" || r.Fast == nil || *r.Fast {
		t.Fatalf("%+v", r)
	}
	if r := shortcode.Resolve("g47xh hi", ans.Models); r.Applies {
		t.Fatalf("a Max-only effort resolved: %+v", r)
	}
}

func TestMoltenModelsDaemonRefuses(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.ListModels(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "internal", Status: 500}
	})
	_, err := call(t, f.n, "cursor.models", `{}`)
	if code(err) != protocol.CodeUnavailable || err.Error() == "" ||
		!strings.Contains(err.Error(), "agent daemon refused to list its models (internal)") {
		t.Fatalf("%v", err)
	}
}

func TestMoltenModelsDaemonGone(t *testing.T) {
	f, d := moltenReady(t)
	d.Stop()
	_, err := call(t, f.n, "cursor.models", `{}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "agent daemon is not reachable") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "bridge") {
		t.Fatalf("%v", err)
	}
}

func TestMoltenModelsMalformedCatalog(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.ListModels(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: map[string]any{"models": "nope"}}
	})
	_, err := call(t, f.n, "cursor.models", `{}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "malformed") {
		t.Fatalf("%v", err)
	}
}

func TestMoltenOffModelsUnchanged(t *testing.T) {
	off := false
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Molten = &off })
	d := f.daemon()
	onGrokModels(d)
	f.cur.run(true)
	_, err := call(t, f.n, "cursor.models", `{}`)
	if code(err) != protocol.CodeUnavailable || !strings.HasSuffix(err.Error(), "Cursor bridge not connected") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.ListModels())) != 0 {
		t.Fatal("molten-off models called the daemon")
	}
}

func TestMoltenModelsBadID(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	_, err := call(t, f.n, "cursor.models", `{"id":"../x"}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.ListModels())) != 0 {
		t.Fatal("a bad id reached the daemon")
	}
}

func TestMoltenModelRowsDropsUnsendable(t *testing.T) {
	variants := []moltenVariant{
		{defNonMax: true, params: []moltenKV{{id: "effort", value: "medium"}}},
		{params: []moltenKV{{id: "effort", value: "Weird Value"}}},
		{max: true, params: []moltenKV{{id: "effort", value: "max"}}},
	}
	rows := moltenModelRows([]moltenModel{
		{id: "bad id"},
		{id: "plain", name: "Plain"},
		{id: "vals", params: []moltenParam{{id: "effort"}}, variants: variants, base: baseParams(variants)},
	})
	if len(rows) != 2 || rows[0].ID != "plain" || rows[0].Display != "Plain" || rows[0].Efforts == nil || rows[0].EffortParam != "" {
		t.Fatalf("%+v", rows)
	}
	v := rows[1]
	if !slices.Equal(v.Efforts, []string{"medium"}) || v.DefaultEffort != "medium" || v.EffortParam != "effort" || v.Fast {
		t.Fatalf("%+v", v)
	}
}

// GPT models name their effort "reasoning"; a boolean of that name is not one.
func TestMoltenModelRowsReasoning(t *testing.T) {
	variants := []moltenVariant{
		{params: []moltenKV{{id: "reasoning", value: "low"}, {id: "fast", value: "false"}}},
		{defNonMax: true, params: []moltenKV{{id: "reasoning", value: "high"}, {id: "fast", value: "false"}}},
		{params: []moltenKV{{id: "reasoning", value: "max"}, {id: "fast", value: "true"}}},
	}
	rows := moltenModelRows([]moltenModel{
		{id: "gpt-6.2-sol", name: "GPT-6.2 Sol", variants: variants, base: baseParams(variants), params: []moltenParam{
			{id: "reasoning", options: []string{"low", "high", "max"}},
			{id: "fast", boolean: true, options: []string{"false", "true"}},
		}},
		{id: "flag", params: []moltenParam{{id: "reasoning", boolean: true, options: []string{"false", "true"}}}},
	})
	g := rows[0]
	if !slices.Equal(g.Efforts, []string{"low", "high", "max"}) || g.DefaultEffort != "high" || g.EffortParam != "reasoning" || !g.Fast || g.DefaultFast {
		t.Fatalf("%+v", g)
	}
	if f := rows[1]; len(f.Efforts) != 0 || f.EffortParam != "" {
		t.Fatalf("%+v", f)
	}
}
