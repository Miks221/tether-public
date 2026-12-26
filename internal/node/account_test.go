package node

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestAccountListUnavailableWithoutAPool(t *testing.T) {
	n, _ := newTestNode(t)
	_, err := call(t, n, string(capability.AccountList), `{}`)
	if code(err) != protocol.CodeUnavailable || err == nil || strings.Contains(err.Error(), "tpk1") {
		t.Fatalf("list without a pool: %v", err)
	}
}

func TestAccountSwitchOffByDefaultAndListOn(t *testing.T) {
	d := capability.DefaultSet()
	if d[capability.AccountSwitch] || d[capability.AccountCapture] || d[capability.AccountToken] || d[capability.AccountPaste] || !d[capability.AccountList] {
		t.Fatal("account.list is on by default; switch, capture, token and paste are off")
	}
	n, _ := newTestNode(t)
	_, err := call(t, n, string(capability.AccountSwitch), `{}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("empty switch: %v", err)
	}
	_, err = call(t, n, string(capability.AccountSwitch), `{"key":"c-1","extra":true}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("unknown field: %v", err)
	}
	raw, _ := json.Marshal(map[string]string{"key": "c-1"})
	_, err = call(t, n, string(capability.AccountSwitch), string(raw))
	if code(err) != protocol.CodeUnavailable {
		t.Fatalf("switch without a pool: %v", err)
	}
}

func sessionJWT(sub string) string {
	head := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`))
	body := base64.RawURLEncoding.EncodeToString([]byte(`{"type":"session","sub":"` + sub + `","exp":4102444800}`))
	return head + "." + body + ".sig"
}

func TestAccountCaptureAndTokenKeepSecretsOut(t *testing.T) {
	n, logs := newTestNode(t)
	_, err := call(t, n, string(capability.AccountCapture), `{"app":"other"}`)
	if code(err) != protocol.CodeBadRequest {
		t.Fatalf("bad app: %v", err)
	}
	_, err = call(t, n, string(capability.AccountCapture), `{"app":"cursor"}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "没有可读的登录") {
		t.Fatalf("capture without a desktop login: %v", err)
	}

	const pasted = "not-a-session"
	_, err = call(t, n, string(capability.AccountToken), `{"access_token":"`+pasted+`"}`)
	if code(err) != protocol.CodeBadRequest || strings.Contains(err.Error(), pasted) || strings.Contains(logs.String(), pasted) {
		t.Fatalf("a rejected token was echoed: %v log %s", err, logs.String())
	}
	_, err = call(t, n, string(capability.AccountToken), `{"access_token":"x","extra":true}`)
	if code(err) != protocol.CodeBadRequest || strings.Contains(err.Error(), "extra") && strings.Contains(err.Error(), "x") {
		t.Fatalf("unknown field: %v", err)
	}
	jwt := sessionJWT("auth0|user_test")
	payload, marshalErr := json.Marshal(map[string]string{"access_token": "user_01ABCDEF::" + jwt})
	if marshalErr != nil {
		t.Fatal(marshalErr)
	}
	_, err = call(t, n, string(capability.AccountToken), string(payload))
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "account pool") ||
		strings.Contains(err.Error(), jwt) || strings.Contains(logs.String(), jwt) || strings.Contains(err.Error(), "user_01ABCDEF") {
		t.Fatalf("a real-looking session reached the pool check without an echo: %v log %s", err, logs.String())
	}
}
