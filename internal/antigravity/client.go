package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

const (
	maxReq  = 1 << 20
	maxResp = 32 << 20
	csrfHdr = "x-codeium-csrf-token"
	rpcPath = "/exa.language_server_pb.LanguageServerService/"
)

var (
	errLoopback = errors.New("antigravity hub refused")
	errTooLarge = errors.New("antigravity response too large")
)

type Client struct {
	Port    int
	Token   string
	Timeout time.Duration
	hc      *http.Client
}

func NewClient(port int, token string, timeout time.Duration) *Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, errLoopback
			}
			if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
				return nil, errLoopback
			}
			return d.DialContext(ctx, "tcp", addr)
		},
		DisableKeepAlives:     false,
		ResponseHeaderTimeout: timeout,
	}
	return &Client{
		Port:    port,
		Token:   token,
		Timeout: timeout,
		hc:      &http.Client{Transport: tr, Timeout: timeout, CheckRedirect: noRedirect},
	}
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func (c *Client) Call(ctx context.Context, method string, req, resp any) error {
	if c == nil || c.Port <= 0 || c.Token == "" {
		return fmt.Errorf("antigravity hub not found")
	}
	if err := checkMethod(method); err != nil {
		return err
	}
	body, err := json.Marshal(req)
	if err != nil {
		return fmt.Errorf("%s: encode", method)
	}
	if len(body) > maxReq {
		return fmt.Errorf("%s: too large", method)
	}
	url := hubURL(c.Port, method)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("%s: request", method)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set(csrfHdr, c.Token)
	httpReq.Host = "127.0.0.1"

	httpResp, err := c.hc.Do(httpReq)
	if err != nil {
		return fmtHubCallErr(method, err)
	}
	defer httpResp.Body.Close()
	limited := io.LimitReader(httpResp.Body, maxResp+1)
	raw, err := io.ReadAll(limited)
	if err != nil {
		return fmt.Errorf("%s: %d", method, httpResp.StatusCode)
	}
	if len(raw) > maxResp {
		return errTooLarge
	}
	if httpResp.StatusCode < 200 || httpResp.StatusCode >= 300 {
		if code, ok := connectJSONError(raw); ok {
			return fmt.Errorf("%s: %d %s", method, httpResp.StatusCode, code)
		}
		return fmt.Errorf("%s: %d", method, httpResp.StatusCode)
	}
	if resp == nil {
		return nil
	}
	if err := json.Unmarshal(raw, resp); err != nil {
		return fmt.Errorf("%s: decode", method)
	}
	return nil
}

func checkMethod(method string) error {
	if method == "" || strings.ContainsAny(method, "/\\ \t\n") {
		return fmt.Errorf("antigravity: bad method")
	}
	return nil
}

func fmtHubCallErr(method string, err error) error {
	if err == nil {
		return nil
	}
	s := err.Error()
	if strings.Contains(s, "connection refused") || errors.Is(err, errLoopback) {
		return fmt.Errorf("%s: unavailable", method)
	}
	return fmt.Errorf("%s: unavailable", method)
}

func connectJSONError(raw []byte) (code string, ok bool) {
	var e struct {
		Code    json.RawMessage `json:"code"`
		Message string          `json:"message"`
	}
	if json.Unmarshal(raw, &e) != nil || len(e.Code) == 0 {
		return "", false
	}
	_ = e.Message
	var s string
	if json.Unmarshal(e.Code, &s) == nil && s != "" {
		return s, true
	}
	var n json.Number
	if json.Unmarshal(e.Code, &n) == nil {
		return n.String(), true
	}
	return "", false
}
