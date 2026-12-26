package kiro

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

var testKey = strings.Repeat("5a", 32)

func testMAC(msg string) []byte {
	k, _ := hex.DecodeString(testKey)
	m := hmac.New(sha256.New, k)
	m.Write([]byte(msg))
	return m.Sum(nil)
}

func TestBridgeVSIXHoldsTheConfigNotTheKey(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "kiro-bridge.key")
	raw, err := BridgeVSIX(BridgeConfig{URL: "ws://127.0.0.1:7421/kiro-bridge", KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for _, f := range zr.File {
		rc, _ := f.Open()
		b, _ := io.ReadAll(rc)
		rc.Close()
		files[f.Name] = string(b)
	}
	for _, name := range []string{"[Content_Types].xml", "extension.vsixmanifest", "extension/package.json", "extension/extension.js", "extension/tether.json"} {
		if _, ok := files[name]; !ok {
			t.Fatalf("vsix lacks %s", name)
		}
	}
	var conf BridgeConfig
	if err := json.Unmarshal([]byte(files["extension/tether.json"]), &conf); err != nil || conf.KeyFile != keyFile || conf.URL != "ws://127.0.0.1:7421/kiro-bridge" {
		t.Fatalf("tether.json %q %v", files["extension/tether.json"], err)
	}
	if !strings.Contains(files["extension.vsixmanifest"], `Version="`+BridgeVersion()+`"`) || BridgeVersion() == "" {
		t.Fatalf("manifest version: %s", files["extension.vsixmanifest"])
	}
}

// bridgeRun is one Node.js process running the extension.
type bridgeRun struct {
	conns  chan *websocket.Conn
	origin chan string
	out    *syncBuf
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// commands lists the vscode commands the extension ran.
func (r *bridgeRun) commands() []string {
	var out []string
	sc := bufio.NewScanner(strings.NewReader(r.out.String()))
	for sc.Scan() {
		var c struct {
			Cmd string `json:"cmd"`
		}
		if json.Unmarshal(sc.Bytes(), &c) == nil && c.Cmd != "" {
			out = append(out, c.Cmd)
		}
	}
	return out
}

// runBridge installs the extension's files for a test server and starts it
// under Node.js; url overrides the server's address when not empty.
func runBridge(t *testing.T, url string, endpoints any) *bridgeRun {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js not installed")
	}
	r := &bridgeRun{conns: make(chan *websocket.Conn, 4), origin: make(chan string, 4), out: &syncBuf{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/kiro-bridge" {
			http.NotFound(w, req)
			return
		}
		r.origin <- req.Header.Get("Origin")
		c, err := websocket.Accept(w, req, nil)
		if err != nil {
			return
		}
		r.conns <- c
		<-req.Context().Done()
	}))
	t.Cleanup(srv.Close)
	if url == "" {
		url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/kiro-bridge"
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "kiro-bridge.key")
	if err := os.WriteFile(keyFile, []byte(testKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ext := filepath.Join(dir, "ext")
	os.MkdirAll(ext, 0o700)
	for _, name := range []string{"extension.js", "package.json"} {
		b, _ := bridgeFiles.ReadFile("bridge/" + name)
		os.WriteFile(filepath.Join(ext, name), b, 0o600)
	}
	conf, _ := json.Marshal(BridgeConfig{URL: url, KeyFile: keyFile})
	os.WriteFile(filepath.Join(ext, "tether.json"), conf, 0o600)
	harness, _ := filepath.Abs(filepath.Join("testdata", "vscode_harness.js"))
	eps, _ := json.Marshal(endpoints)
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, nodeBin, harness, filepath.Join(ext, "extension.js"))
	cmd.Env = append(os.Environ(), "KIRO_TEST_FOLDERS="+mustJSON([]string{dir}), "KIRO_TEST_ENDPOINTS="+string(eps))
	cmd.Stdout, cmd.Stderr = r.out, r.out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cancel()
		cmd.Wait()
	})
	return r
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

func (r *bridgeRun) next(t *testing.T) *websocket.Conn {
	t.Helper()
	select {
	case c := <-r.conns:
		return c
	case <-time.After(10 * time.Second):
		t.Fatalf("the extension did not connect; output:\n%s", r.out.String())
		return nil
	}
}

// handshake plays the node: challenge, check the answer, send proof.
func handshake(t *testing.T, ctx context.Context, c *websocket.Conn, proof func(nonce, challenge string) string) {
	t.Helper()
	b := make([]byte, 32)
	rand.Read(b)
	challenge := hex.EncodeToString(b)
	if err := wsjson.Write(ctx, c, map[string]string{"challenge": challenge}); err != nil {
		t.Fatal(err)
	}
	var ans struct {
		HMAC   string `json:"hmac"`
		Nonce  string `json:"nonce"`
		Bridge int    `json:"bridge"`
		Hello  struct {
			Version string `json:"version"`
		} `json:"hello"`
	}
	if err := wsjson.Read(ctx, c, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.HMAC != hex.EncodeToString(testMAC(challenge)) || ans.Bridge != BridgeProtocol || len(ans.Nonce) != 64 || ans.Hello.Version != BridgeVersion() {
		t.Fatalf("answer %+v", ans)
	}
	if err := wsjson.Write(ctx, c, map[string]any{"ok": true, "proof": proof(ans.Nonce, challenge)}); err != nil {
		t.Fatal(err)
	}
}

func goodProof(nonce, challenge string) string {
	return hex.EncodeToString(testMAC("tether-node|" + nonce + "|" + challenge))
}

func TestBridgeScriptReportsAfterTheNodesProof(t *testing.T) {
	eps := []map[string]any{{"port": 61115, "token": "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b", "windowId": 4, "headless": true, "folders": []map[string]string{{"label": "p", "path": "/c:/w/p"}}}}
	folder := "/c:/w/p" // a URI path, which is a local path outside Windows
	if runtime.GOOS == "windows" {
		folder = `c:\w\p`
	}
	r := runBridge(t, "", eps)
	c := r.next(t)
	defer c.CloseNow()
	if o := <-r.origin; o != "" {
		t.Fatalf("the extension sent Origin %q", o)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handshake(t, ctx, c, goodProof)
	var hello struct {
		Hello struct {
			Folders []string `json:"folders"`
			Version string   `json:"version"`
		} `json:"hello"`
	}
	if err := wsjson.Read(ctx, c, &hello); err != nil || len(hello.Hello.Folders) != 1 || hello.Hello.Version != BridgeVersion() {
		t.Fatalf("hello %+v %v", hello, err)
	}
	var rep struct {
		Op   string `json:"op"`
		Data []struct {
			Port     int      `json:"port"`
			Token    string   `json:"token"`
			WindowID int      `json:"window_id"`
			Headless bool     `json:"headless"`
			Folders  []string `json:"folders"`
		} `json:"data"`
		Folders []string `json:"folders"`
	}
	if err := wsjson.Read(ctx, c, &rep); err != nil || rep.Op != "endpoints" || len(rep.Data) != 1 || len(rep.Folders) != 1 {
		t.Fatalf("report %+v %v", rep, err)
	}
	if d := rep.Data[0]; d.Port != 61115 || d.WindowID != 4 || !d.Headless || len(d.Folders) != 1 || d.Folders[0] != folder || len(d.Token) != 36 {
		t.Fatalf("endpoint %+v", d)
	}
	if err := wsjson.Write(ctx, c, map[string]any{"id": "1", "op": "sessions.create"}); err != nil {
		t.Fatal(err)
	}
	var created struct {
		ID     string `json:"id"`
		OK     bool   `json:"ok"`
		Result struct {
			SessionID string `json:"session_id"`
		} `json:"result"`
	}
	if err := wsjson.Read(ctx, c, &created); err != nil || created.ID != "1" || !created.OK || created.Result.SessionID != "sess_00000000-0000-4000-8000-0000000000ff" {
		t.Fatalf("create %+v %v", created, err)
	}
	for _, op := range []map[string]any{
		{"id": "2", "op": "sessions.show", "args": map[string]string{"id": "fail"}},
		{"id": "3", "op": "workbench.action.terminal.new"},
		{"id": "4", "op": "sessions.show", "args": map[string]string{"id": "sess_x"}},
	} {
		wsjson.Write(ctx, c, op)
	}
	var failed, shown struct {
		ID    string `json:"id"`
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := wsjson.Read(ctx, c, &failed); err != nil || failed.ID != "2" || failed.OK || failed.Error != "failed" {
		t.Fatalf("failed op %+v %v", failed, err)
	}
	if err := wsjson.Read(ctx, c, &shown); err != nil || shown.ID != "4" || !shown.OK {
		t.Fatalf("an unknown op must get no answer; then %+v %v", shown, err)
	}
	cmds := strings.Join(r.commands(), ",")
	if strings.Contains(cmds, "workbench.") || !strings.Contains(cmds, "kiroAgent.sessions.create") {
		t.Fatalf("commands %s", cmds)
	}
}

func TestBridgeScriptRefusesAWrongProof(t *testing.T) {
	r := runBridge(t, "", []any{map[string]any{"port": 61115, "token": "0f8e7d6c-5b4a-4938-8271-605f4e3d2c1b"}})
	c := r.next(t)
	defer c.CloseNow()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	handshake(t, ctx, c, func(nonce, challenge string) string { return hex.EncodeToString(testMAC(challenge)) })
	var frame json.RawMessage
	if err := wsjson.Read(ctx, c, &frame); err == nil {
		t.Fatalf("the extension answered a node without the key: %s", frame)
	}
	if strings.Contains(r.out.String(), "getAgentEndpoints") {
		t.Fatal("the extension read the endpoints before the node's proof")
	}
}

func TestBridgeScriptConnectsOnlyToLoopback(t *testing.T) {
	r := runBridge(t, "ws://example.com:7421/kiro-bridge", []any{})
	select {
	case <-r.conns:
		t.Fatal("connected")
	case <-time.After(1500 * time.Millisecond):
	}
	if len(r.commands()) != 0 {
		t.Fatalf("commands ran: %v", r.commands())
	}
}
