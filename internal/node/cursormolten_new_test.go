package node

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	moltenspec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	core "github.com/Miks221/tether-public/internal/cursor/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
	"github.com/Miks221/tether-public/internal/protocol"
)

func moltenNewArgs(t *testing.T, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func grokCatalog() map[string]any {
	m := moltenspec.Spec().Models
	effort := map[string]any{
		m.ParamID: "reasoning_effort", m.Name: "Effort",
		m.Options: []any{
			map[string]any{m.Value: "low"},
			map[string]any{m.Value: "high"},
			map[string]any{m.Value: "xhigh"},
		},
	}
	fast := map[string]any{
		m.ParamID: "fast", m.Name: "Fast", m.Boolean: true,
		m.Options: []any{map[string]any{m.Value: "false"}, map[string]any{m.Value: "true"}},
	}
	def := map[string]any{
		m.VarDefault: true,
		m.Params:     []any{map[string]any{m.ParamID: "reasoning_effort", m.Value: "low"}},
	}
	maxv := map[string]any{
		m.VarMax: true,
		m.Params: []any{map[string]any{m.ParamID: "reasoning_effort", m.Value: "xhigh"}},
	}
	grok := map[string]any{
		m.ID: "grok-4.7", m.Name: "Grok 4.7",
		m.Params: []any{effort, fast}, m.Variants: []any{def, maxv},
	}
	only := map[string]any{m.ID: "max-only", m.MaxOnly: true}
	return map[string]any{m.Models: []any{grok, only}}
}

func onGrokModels(d *rpctest.Daemon) {
	d.On(rpc.ListModels(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Body: grokCatalog()}
	})
}

func onNewChat(d *rpctest.Daemon) {
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{} })
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply { return moltenLanded("turn-new", "turn-new") })
}

func TestMoltenNewChatCreatesAndSends(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	var logs syncBuffer
	f.n.log = slog.New(slog.NewJSONHandler(&logs, nil))
	ws := t.TempDir()
	res, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "reply with the word ok",
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := res.(map[string]any)
	id, _ := got["conversation"].(string)
	if got["opened"] != true || id == "" {
		t.Fatalf("%v", got)
	}
	if len(d.CallsTo(rpc.ListModels())) != 0 {
		t.Fatal("a chat with no model listed models")
	}
	creates := d.CallsTo(rpc.CreateSession())
	sends := d.CallsTo(rpc.SendMessage())
	if len(creates) != 1 || len(sends) != 1 {
		t.Fatalf("create %d send %d", len(creates), len(sends))
	}
	b := moltenspec.Spec()
	body := decodeBody(t, creates[0].Body)
	if body[b.Create.Session] != id {
		t.Fatalf("session %v want %s", body[b.Create.Session], id)
	}
	client, _ := body[b.Create.Client].(string)
	opts, _ := body[b.Create.Options].(map[string]any)
	paths, _ := opts[b.Create.Paths].([]any)
	if client == "" || opts[b.Create.Policy] != b.Create.PolicyUser || len(paths) != 1 || paths[0] != ws {
		t.Fatalf("create %#v", body)
	}
	sent := decodeBody(t, sends[0].Body)
	if sent[b.Send.Session] != id || sent[b.Send.Text] != "reply with the word ok" || sent[b.Create.Client] != client {
		t.Fatalf("send %#v", sent)
	}
	if _, ok := sent[b.Models.Requested]; ok {
		t.Fatalf("model-less send carried a model: %#v", sent)
	}
	opts2, _ := sent[b.Send.Options].(map[string]any)
	if opts2[b.Send.OmitFiles] != true || opts2[b.Send.HostHooks] != true || sent[b.Send.MessageID] == "" {
		t.Fatalf("send shape %#v", sent)
	}
	if !strings.Contains(logs.String(), "new chat created via molten") || strings.Contains(logs.String(), "reply with the word ok") {
		t.Fatalf("log %s", logs.String())
	}
}

func TestMoltenNewChatCarriesModel(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	onNewChat(d)
	ws := t.TempDir()
	fast := true
	res, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "reply with the word ok",
		"model": "grok-4.7", "effort": "high", "fast": fast,
	}))
	if err != nil {
		t.Fatal(err)
	}
	id := res.(map[string]any)["conversation"]
	order := daemonOrder(d)
	if strings.Join(order, ",") != "ListModels,CreateSession,SendMessage" {
		t.Fatalf("order %v", order)
	}
	b := moltenspec.Spec()
	sent := decodeBody(t, d.CallsTo(rpc.SendMessage())[0].Body)
	if sent[b.Send.Session] != id {
		t.Fatalf("session %v", sent[b.Send.Session])
	}
	rm, _ := sent[b.Models.Requested].(map[string]any)
	if rm[b.Models.ID] != "grok-4.7" || rm[b.Models.MaxMode] != false {
		t.Fatalf("requested %#v", rm)
	}
	params, _ := rm[b.Models.Params].([]any)
	got := map[string]string{}
	for _, p := range params {
		row, _ := p.(map[string]any)
		got[row[b.Models.ParamID].(string)] = row[b.Models.Value].(string)
	}
	if got["reasoning_effort"] != "high" || got["fast"] != "true" {
		t.Fatalf("parameters %#v", params)
	}
}

func TestMoltenNewChatModelOnlyUsesDefaultVariant(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	onNewChat(d)
	ws := t.TempDir()
	if _, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi", "model": "grok-4.7",
	})); err != nil {
		t.Fatal(err)
	}
	b := moltenspec.Spec()
	sent := decodeBody(t, d.CallsTo(rpc.SendMessage())[0].Body)
	rm := sent[b.Models.Requested].(map[string]any)
	params := rm[b.Models.Params].([]any)
	if len(params) != 1 {
		t.Fatalf("parameters %#v", params)
	}
	row := params[0].(map[string]any)
	if row[b.Models.ParamID] != "reasoning_effort" || row[b.Models.Value] != "low" || rm[b.Models.MaxMode] != false {
		t.Fatalf("requested %#v", rm)
	}
}

func TestMoltenNewChatRefusesUnknownModel(t *testing.T) {
	f, d := moltenReady(t)
	onGrokModels(d)
	onNewChat(d)
	ws := t.TempDir()
	cases := []struct{ model, effort, want string }{
		{"nope", "", "no such model"},
		{"max-only", "", "Max Mode"},
		{"grok-4.7", "medium", "no such effort"},
		{"grok-4.7", "xhigh", "Max Mode"},
	}
	for _, c := range cases {
		_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
			"workspace": ws, "prompt": "hi", "model": c.model, "effort": c.effort,
		}))
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), "nothing was sent") {
			t.Fatalf("%s %s: %v", c.model, c.effort, err)
		}
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a refused model opened a session")
	}
}

func TestMoltenNewChatRefusesUncarriedModel(t *testing.T) {
	f, d := moltenReady(t)
	b, _ := f.n.moltenBundle()
	blank := *b
	blank.Models = adapters.DaemonModels{}
	ws := t.TempDir()
	_, err := f.n.openMoltenChat(context.Background(), Caller{}, &blank, ws, "hi", "grok-4.7", "", nil, nil)
	if code(err) != protocol.CodeUnsupported || !strings.Contains(err.Error(), "chosen model") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.ListModels())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("an uncarried model reached the daemon")
	}
}

func TestMoltenNewChatBadWorkspace(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	file := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for _, ws := range []string{"", "relative", missing, file} {
		_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
			"workspace": ws, "prompt": "hi",
		}))
		if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "workspace") {
			t.Fatalf("%q: %v", ws, err)
		}
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a bad workspace reached the daemon")
	}
}

func TestMoltenNewChatPicturesRefused(t *testing.T) {
	f, d := moltenReady(t)
	onNewChat(d)
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi", "attachments": []string{"pic"},
	}))
	if code(err) != protocol.CodeUnsupported || !strings.Contains(err.Error(), "pictures") || !strings.Contains(err.Error(), "nothing was sent") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 || len(d.CallsTo(rpc.ListModels())) != 0 {
		t.Fatal("pictures reached the daemon")
	}
}

func TestMoltenNewChatDaemonError(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "failed_precondition", Status: 400}
	})
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "failed_precondition") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 1 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a failed create was followed by a send")
	}
}

func TestMoltenNewChatSendErrorDoesNotRetry(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{} })
	d.On(rpc.SendMessage(), func(rpctest.Call) rpctest.Reply {
		return rpctest.Reply{Code: "not_found", Status: 404}
	})
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "not_found") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 1 || len(d.CallsTo(rpc.SendMessage())) != 1 {
		t.Fatal("the first prompt was sent again")
	}
}

func TestMoltenNewChatCreateTransportNotRetried(t *testing.T) {
	f, d := moltenReady(t)
	d.On(rpc.CreateSession(), func(rpctest.Call) rpctest.Reply { return rpctest.Reply{Drop: true} })
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "not tried again") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 1 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("a dropped create was tried again")
	}
}

func TestMoltenOffNewChatUnchanged(t *testing.T) {
	off := false
	f := moltenFix(t, func(c *config.Node) { c.Cursor.Molten = &off })
	d := f.daemon()
	f.cur.run(false)
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi", "model": "grok-4.7",
	}))
	if err == nil || strings.Contains(err.Error(), "not available while Molten") {
		t.Fatalf("%v", err)
	}
	if len(d.CallsTo(rpc.CreateSession())) != 0 || len(d.CallsTo(rpc.ListModels())) != 0 || len(d.CallsTo(rpc.SendMessage())) != 0 {
		t.Fatal("molten-off new chat called the daemon")
	}
}

func TestMoltenNewChatMissingDaemon(t *testing.T) {
	f := moltenFix(t)
	f.cur.run(true)
	f.n.setMoltenSurface(core.SurfaceMolten)
	ws := t.TempDir()
	_, err := call(t, f.n, "conversation.new", moltenNewArgs(t, map[string]any{
		"workspace": ws, "prompt": "hi",
	}))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "Molten is not taking writes") {
		t.Fatalf("%v", err)
	}
}

func daemonOrder(d *rpctest.Daemon) []string {
	var out []string
	for _, c := range d.Calls() {
		switch c.Method {
		case rpc.ListModels(), rpc.CreateSession(), rpc.SendMessage():
			out = append(out, c.Name)
		}
	}
	return out
}
