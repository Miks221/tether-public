package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
)

func TestPluginAccountAdd(t *testing.T) {
	const token = "refresh-token-value" // alloc: fake test fixture
	payload := []byte(`{"refresh_token":"` + token + `","email":"a@x.com"}`)
	params, _ := json.Marshal(map[string]any{"app": "antigravity", "payload": json.RawMessage(payload)})
	m := &Manager{log: slog.New(slog.NewTextHandler(io.Discard, nil)), ctx: context.Background()}

	if _, rpc := m.handleHost("shop", map[string]bool{}, "account.add", params); rpc == nil || rpc.Message != "permission denied" || strings.Contains(rpc.Message, token) {
		t.Fatal("missing permission")
	}

	m.opt.Add = func(context.Context, string, json.RawMessage) (string, string, error) {
		return "", "", errors.New("refused " + token)
	}
	if _, rpc := m.handleHost("shop", map[string]bool{permAccounts: true}, "account.add", params); rpc == nil || strings.Contains(rpc.Message, token) {
		t.Fatal("error contained the payload")
	}

	m.opt.Add = func(_ context.Context, app string, raw json.RawMessage) (string, string, error) {
		if app != "antigravity" || !json.Valid(raw) {
			return "", "", errors.New("bad")
		}
		return "a-1234567890", "a@x.com", nil
	}
	got, rpc := m.handleHost("shop", map[string]bool{permAccounts: true}, "account.add", params)
	if rpc != nil {
		t.Fatal("add failed")
	}
	b, _ := json.Marshal(got)
	if strings.Contains(string(b), token) || !strings.Contains(string(b), `"id":"a-1234567890"`) || !strings.Contains(string(b), "a@x.com") {
		t.Fatal("result shape")
	}

	if _, rpc := m.handleHost("shop", map[string]bool{permAccounts: true}, "account.add", []byte(`{"app":"antigravity","payload":{"refresh_token":"`+token+`"},"extra":true}`)); rpc == nil || rpc.Message != "account.add takes app and payload" || strings.Contains(rpc.Message, token) {
		t.Fatal("bad payload echoed")
	}
}
