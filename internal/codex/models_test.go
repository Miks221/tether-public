package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// fakeModelList answers model/list a page at a time, refusing it before the
// handshake or without the parameters the desktop app sends. Mode "many"
// offers 450 models.
func fakeModelList(out *json.Encoder, id, params json.RawMessage, ready bool, mode string) {
	var raw map[string]json.RawMessage
	var p struct {
		Cursor        *string `json:"cursor"`
		IncludeHidden bool    `json:"includeHidden"`
		Limit         int     `json:"limit"`
	}
	_ = json.Unmarshal(params, &raw)
	_ = json.Unmarshal(params, &p)
	if _, ok := raw["cursor"]; !ready || !ok || !p.IncludeHidden || p.Limit != 100 {
		out.Encode(map[string]any{"id": id, "error": map[string]any{"message": fmt.Sprintf("model/list %s (initialized: %v)", params, ready)}})
		return
	}
	if at := os.Getenv("TETHER_FAKE_CWD"); at != "" {
		wd, _ := os.Getwd()
		_ = os.WriteFile(at, []byte(wd), 0o600)
	}
	if mode == "many" {
		from := 0
		if p.Cursor != nil {
			from, _ = strconv.Atoi(strings.TrimPrefix(*p.Cursor, "c"))
		}
		var data []any
		for i := from; i < 450 && i < from+p.Limit; i++ {
			data = append(data, map[string]any{"model": fmt.Sprintf("m-%03d", i), "displayName": "M", "supportedReasoningEfforts": []any{}})
		}
		out.Encode(map[string]any{"id": id, "result": map[string]any{"data": data, "nextCursor": fmt.Sprintf("c%d", from+p.Limit)}})
		return
	}
	if p.Cursor == nil {
		out.Encode(map[string]any{"id": id, "result": map[string]any{"nextCursor": "page-2", "data": []any{
			map[string]any{"model": "gpt-6-astra", "displayName": "GPT-6 Astra\n  fast", "description": "x",
				"supportedReasoningEfforts": []any{map[string]any{"reasoningEffort": "low", "description": "quick"}, map[string]any{"reasoningEffort": "high"}},
				"defaultReasoningEffort":    "high", "isDefault": true},
			map[string]any{"displayName": "no slug"},
			"not a model",
		}}})
		return
	}
	out.Encode(map[string]any{"id": id, "result": map[string]any{"nextCursor": nil, "data": []any{
		map[string]any{"model": "gpt-old", "displayName": strings.Repeat("é", 80), "hidden": true, "supportedReasoningEfforts": []any{"medium"}},
	}}})
}

func TestListModels(t *testing.T) {
	p := fakeCLI(t, "")
	cwd := filepath.Join(t.TempDir(), "cwd")
	t.Setenv("TETHER_FAKE_CWD", cwd)
	models, err := ListModels(context.Background(), p)
	if err != nil {
		t.Fatal(err)
	}
	want := []Model{
		{ID: "gpt-6-astra", Display: "GPT-6 Astra fast", Efforts: []string{"low", "high"}, DefaultEffort: "high"},
		{ID: "gpt-old", Display: strings.Repeat("é", 50), Efforts: []string{"medium"}, Hidden: true},
	}
	if !reflect.DeepEqual(models, want) {
		t.Fatalf("models\n got %+v\nwant %+v", models, want)
	}
	// it ran in a folder of its own, gone once it ended
	b, err := os.ReadFile(cwd)
	if err != nil {
		t.Fatal(err)
	}
	if dir := string(b); !strings.HasPrefix(filepath.Base(dir), "tether-codex-models-") {
		t.Fatalf("the app-server ran in %q", dir)
	} else if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("its folder is still there: %v", err)
	}
}

func TestListModelsBounded(t *testing.T) {
	models, err := ListModels(context.Background(), fakeCLI(t, "many"))
	if err != nil {
		t.Fatal(err)
	}
	if len(models) != maxListedModels || models[0].ID != "m-000" || models[maxListedModels-1].ID != "m-199" {
		t.Fatalf("%d models, first %+v", len(models), models[0])
	}
}

func TestListModelsNeedsCLI(t *testing.T) {
	if _, err := ListModels(context.Background(), Paths{}); !errors.Is(err, ErrNoCLI) {
		t.Fatalf("got %v", err)
	}
}

func TestIPCThreadSettings(t *testing.T) {
	client, server := net.Pipe()
	defer server.Close()
	r := fakeRouter{t, server}
	answer := func(m map[string]any, result any) {
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "success", "result": result})
	}
	settings := func(m map[string]any) map[string]any {
		p, _ := m["params"].(map[string]any)
		s, _ := p["threadSettings"].(map[string]any)
		if m["method"] != "thread-follower-update-thread-settings" || m["version"] != float64(2) || p["conversationId"] != idA {
			t.Errorf("update settings %v", m)
		}
		return s
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		answer(r.read(), map[string]any{"clientId": "c-tether"})

		m := r.read()
		if s := settings(m); len(s) != 2 || s["model"] != "gpt-6-astra" || s["effort"] != "high" {
			t.Errorf("model and effort %v", s)
		}
		answer(m, map[string]any{"applied": true})

		m = r.read() // an effort alone leaves the model as it is
		if s := settings(m); len(s) != 1 || s["effort"] != "low" {
			t.Errorf("effort alone %v", s)
		}
		answer(m, map[string]any{"result": map[string]any{"applied": true}})

		m = r.read()
		settings(m)
		answer(m, map[string]any{"result": map[string]any{"applied": false}})

		m = r.read()
		settings(m)
		answer(m, map[string]any{})

		m = r.read()
		if p, _ := m["params"].(map[string]any); m["method"] != "thread-follower-read-model-settings" || m["version"] != float64(1) || p["conversationId"] != idA {
			t.Errorf("read settings %v", m)
		}
		answer(m, map[string]any{"settings": map[string]any{"model": "gpt-6-astra", "reasoningEffort": "xhigh"}})

		m = r.read()
		answer(m, map[string]any{"result": map[string]any{"settings": map[string]any{"model": "gpt-old"}}})

		m = r.read()
		r.write(map[string]any{"type": "response", "requestId": m["requestId"], "resultType": "error", "error": "no-client-found"})
	}()
	ctx := context.Background()
	c, err := newIPC(ctx, client)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := c.UpdateThreadSettings(ctx, idA, "gpt-6-astra", "high"); err != nil {
		t.Fatalf("applied: %v", err)
	}
	if err := c.UpdateThreadSettings(ctx, idA, "", "low"); err != nil {
		t.Fatalf("applied, wrapped: %v", err)
	}
	var re *RequestError
	if err := c.UpdateThreadSettings(ctx, idA, "gpt-6-astra", ""); !errors.As(err, &re) || re.Reason != "not applied" {
		t.Fatalf("not applied: %v", err)
	}
	if err := c.UpdateThreadSettings(ctx, idA, "gpt-6-astra", ""); !errors.As(err, &re) || re.Reason != "unexpected answer" {
		t.Fatalf("no applied: %v", err)
	}
	if s, err := c.ReadModelSettings(ctx, idA); err != nil || s != (ModelSettings{Model: "gpt-6-astra", Effort: "xhigh"}) {
		t.Fatalf("read: %+v %v", s, err)
	}
	if s, err := c.ReadModelSettings(ctx, idA); err != nil || s != (ModelSettings{Model: "gpt-old"}) {
		t.Fatalf("read, wrapped: %+v %v", s, err)
	}
	if _, err := c.ReadModelSettings(ctx, idA); !errors.Is(err, ErrNoOwner) {
		t.Fatalf("no window: %v", err)
	}
	<-done
}
