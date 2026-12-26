package suggest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxBody = 1 << 20

// requestTimeout is the completion deadline. Tests shorten it.
var requestTimeout = 15 * time.Second

// Input is one completion. KeyFile is read on the call.
type Input struct {
	BaseURL    string
	ModelID    string
	KeyFile    string
	NoThinking bool
	System     string
	User       string
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type thinkingBody struct {
	Type string `json:"type"`
}

type chatRequest struct {
	Model          string            `json:"model"`
	Messages       []chatMessage     `json:"messages"`
	MaxTokens      int               `json:"max_tokens"`
	Temperature    float64           `json:"temperature"`
	ResponseFormat map[string]string `json:"response_format"`
	Thinking       *thinkingBody     `json:"thinking,omitempty"`
}

// Generate reads the key and asks the model. A transport failure, a non-2xx
// status, or a reply that is not JSON replies is an error and carries no
// response body.
func Generate(ctx context.Context, in Input) ([]string, error) {
	key, err := ReadKeyFile(in.KeyFile)
	if err != nil {
		return nil, err
	}
	content, err := complete(ctx, in, key)
	if err != nil {
		return nil, err
	}
	items, err := parseReplyItems(content)
	if err != nil {
		return nil, err
	}
	return cleanItems(items), nil
}

func complete(ctx context.Context, in Input, key string) (string, error) {
	rawURL, err := chatURL(in.BaseURL)
	if err != nil {
		return "", err
	}
	body := chatRequest{
		Model: in.ModelID,
		Messages: []chatMessage{
			{Role: "system", Content: in.System},
			{Role: "user", Content: in.User},
		},
		MaxTokens:      300,
		Temperature:    0.7,
		ResponseFormat: map[string]string{"type": "json_object"},
	}
	if in.NoThinking {
		body.Thinking = &thinkingBody{Type: "disabled"}
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return "", ErrUnavailable
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(payload))
	if err != nil {
		return "", ErrUnavailable
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := newClient().Do(req)
	if err != nil {
		return "", ErrUnavailable
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return "", ErrUnavailable
	}
	if len(data) > maxBody {
		return "", ErrUnavailable
	}
	if resp.StatusCode/100 != 2 {
		return "", &statusError{code: resp.StatusCode}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(data, &out) != nil || len(out.Choices) == 0 {
		return "", ErrUnparsed
	}
	return out.Choices[0].Message.Content, nil
}

func chatURL(base string) (string, error) {
	raw := strings.TrimRight(strings.TrimSpace(base), "/") + "/chat/completions"
	if !allowedEndpoint(raw) {
		return "", ErrUnavailable
	}
	return raw, nil
}

// newClient does not use an environment proxy and does not follow redirects,
// so a bearer token is not sent to another host. Each call gets its own
// transport, so it keeps no connection open afterwards.
func newClient() *http.Client {
	return &http.Client{
		Timeout:       requestTimeout,
		Transport:     &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// allowedEndpoint is https, or http on the loopback names tests use.
// The host is the parsed hostname, and userinfo is refused.
func allowedEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return true
	case "http":
		switch u.Hostname() {
		case "127.0.0.1", "localhost", "::1":
			return true
		}
	}
	return false
}

type statusError struct{ code int }

func (e *statusError) Error() string { return fmt.Sprintf("suggest: http %d", e.code) }

func (e *statusError) Unwrap() error { return ErrUnavailable }
