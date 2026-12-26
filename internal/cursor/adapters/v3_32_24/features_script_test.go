package v3_32_24

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	loginproto "github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/tokendeliver"
)

func TestFeatureTablesPinned(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("features", "moltenlogin", "testdata", "engine-3.32.25.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	want := strings.TrimSpace(string(raw))
	f := moltenlogin.Feature()
	if got := f.Builds["3.32.25"][moltenlogin.EngineRel]; got != want || len(got) != 64 {
		t.Fatalf("pinned hash %q", got)
	}
	if _, ok := f.Builds["3.32.24"]; ok {
		t.Fatal("3.32.24 must not carry the 3.32.25 engine hash")
	}
	snippet, err := os.ReadFile(filepath.Join("features", "moltenlogin", "testdata", "engine-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count(snippet, []byte("browserSignInListeners=new Set;")) != 1 {
		t.Fatal("field anchor count")
	}
	if bytes.Count(snippet, []byte("this.openUrl(n),this.publish();")) != 1 {
		t.Fatal("open anchor count")
	}
	if f.Anchor(moltenlogin.EngineRel, snippet) != 1 {
		t.Fatal("anchor")
	}
	if f.Anchor(moltenlogin.EngineRel, append(snippet, snippet...)) != 0 {
		t.Fatal("duplicated anchor counted as one")
	}
	if len(f.NewFiles) != 1 || f.NewFiles[0].Rel != moltenlogin.ScriptRel || f.NewFiles[0].Mode != 0o600 {
		t.Fatalf("script file %+v", f.NewFiles)
	}
	key := bytes.Repeat([]byte{0x11}, 32)
	f.Bind("ws://127.0.0.1:9/molten-login", key)
	a, err := f.Transform(moltenlogin.EngineRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	b, err := f.Transform(moltenlogin.EngineRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, b) {
		t.Fatal("transform is not deterministic")
	}
	clause := "console.log(`[engine] opening browser ${t} uuid=${e.uuid}`),this.openUrl(n)"
	if bytes.Count(a, []byte(clause)) != 1 || !bytes.Contains(a, []byte(",this.publish();")) {
		t.Fatal("unarmed open statement was not kept")
	}
	if bytes.Contains(a, []byte("browserSignInListeners=new Set;")) {
		t.Fatal("field initializer was left unhooked")
	}
	script, err := f.Transform(moltenlogin.ScriptRel, nil)
	if err != nil {
		t.Fatal(err)
	}
	again, err := f.Transform(moltenlogin.ScriptRel, nil)
	if err != nil || !bytes.Equal(script, again) {
		t.Fatal("script render drifted")
	}
	if regexp.MustCompile(`globalThis\s*(?:[.\[][^\n;]*\s*=\s*|=\s*)`).Match(script) {
		t.Fatal("script writes a global")
	}
}

func TestMoltenEngineBeginNoBrowser(t *testing.T) {
	rep, res, out := runLoginScript(t, "ok")
	if !rep.OK || rep.URL == "" || strings.Contains(rep.URL, " ") {
		t.Fatalf("begin %+v", rep)
	}
	if res.Opens != 0 || res.SignIns != 1 {
		t.Fatalf("opens=%d signIns=%d logs=%v", res.Opens, res.SignIns, res.Logs)
	}
	assertNoBrowserNoise(t, out, res)
	blocked, bres, _ := runLoginScript(t, "no-session")
	if !strings.HasPrefix(blocked.Error, "refused:") || bres.SignIns != 0 || bres.Opens != 0 {
		t.Fatalf("no-session %+v signIns=%d opens=%d", blocked, bres.SignIns, bres.Opens)
	}
	xai, xres, _ := runLoginScript(t, "xai")
	if !strings.HasPrefix(xai.Error, "refused:") || xres.SignIns != 0 || xres.Opens != 0 {
		t.Fatalf("xai %+v signIns=%d opens=%d", xai, xres.SignIns, xres.Opens)
	}
}

func TestMoltenEngineBeginReplaces(t *testing.T) {
	reps, res, out := runLoginScriptMany(t, "twice")
	if len(reps) != 2 || !reps[0].OK || !reps[1].OK || reps[0].URL == "" || reps[0].URL == reps[1].URL {
		t.Fatalf("replies %+v", reps)
	}
	if res.Opens != 0 || res.SignIns != 2 || len(res.URLs) != 2 || res.URLs[1] != reps[1].URL {
		t.Fatalf("result %+v", res)
	}
	assertNoBrowserNoise(t, out, res)
}

func TestPatchScriptNoGlobalSymbol(t *testing.T) {
	_, res, out := runLoginScript(t, "global")
	if len(res.Leaked) != 0 {
		t.Fatalf("globals %v out %s", res.Leaked, out)
	}
	if strings.Contains(out, "opening browser") {
		t.Fatal(out)
	}
}

type loginReply struct {
	OK    bool
	URL   string
	Error string
}

type loginResult struct {
	Opens   int      `json:"opens"`
	SignIns int      `json:"signIns"`
	Logs    []string `json:"logs"`
	Leaked  []string `json:"leaked"`
	URLs    []string `json:"urls"`
	Error   string   `json:"error"`
}

func assertNoBrowserNoise(t *testing.T, out string, res loginResult) {
	t.Helper()
	blob := out + strings.Join(res.Logs, "\n")
	for _, bad := range []string{"opening browser", "OPENURL", "loginDeepControl"} {
		if strings.Contains(blob, bad) {
			t.Fatalf("output contains %q", bad)
		}
	}
}

func runLoginScript(t *testing.T, mode string) (loginReply, loginResult, string) {
	t.Helper()
	reps, res, out := runLoginScriptMany(t, mode)
	if len(reps) == 0 {
		return loginReply{}, res, out
	}
	return reps[0], res, out
}

func runLoginScriptMany(t *testing.T, mode string) ([]loginReply, loginResult, string) {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js not installed")
	}
	key := bytes.Repeat([]byte{0x5a}, 32)
	got := make(chan []loginReply, 1)
	var srv *httptest.Server
	if mode != "global" {
		var once atomic.Bool
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !once.CompareAndSwap(false, true) {
				http.Error(w, "once", http.StatusServiceUnavailable)
				return
			}
			ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer ws.Close(websocket.StatusNormalClosure, "")
			got <- scriptHandshake(t, ws, key, mode)
		}))
		defer srv.Close()
	}
	dir := t.TempDir()
	f := moltenlogin.Feature()
	url := "ws://127.0.0.1:9/molten-login"
	if srv != nil {
		url = "ws" + strings.TrimPrefix(srv.URL, "http") + "/molten-login"
	}
	f.Bind(url, key)
	snippet, err := os.ReadFile(filepath.Join("features", "moltenlogin", "testdata", "engine-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	engine, err := f.Transform(moltenlogin.EngineRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	script, err := f.Transform(moltenlogin.ScriptRel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "engine.js"), engine, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tether-molten-login.cjs"), script, 0o600); err != nil {
		t.Fatal(err)
	}
	resultPath := filepath.Join(dir, "result.json")
	if err := os.WriteFile(filepath.Join(dir, "harness.js"), []byte(loginHarness), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, "harness.js")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "MODE="+mode, "RESULT="+resultPath)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var replies []loginReply
	if mode == "global" {
		if err := cmd.Wait(); err != nil {
			t.Fatalf("script: %v\n%s", err, output.String())
		}
	} else {
		select {
		case replies = <-got:
		case <-ctx.Done():
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			t.Fatalf("no handshake reply\n%s", output.String())
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("result: %v output %s", err, output.String())
	}
	var res loginResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatal(err)
	}
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	return replies, res, output.String()
}

func scriptHandshake(t *testing.T, ws *websocket.Conn, key []byte, mode string) []loginReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		t.Fatal(err)
	}
	var hello struct {
		HMAC     string `json:"hmac"`
		Nonce    string `json:"nonce"`
		Protocol int    `json:"protocol"`
		Role     string `json:"role"`
	}
	if err := wsjson.Read(ctx, ws, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Role != "engine" || hello.Protocol != adapters.MoltenLoginProtocol {
		t.Fatalf("hello %+v", hello)
	}
	mac, err := hex.DecodeString(hello.HMAC)
	if err != nil || !hmac.Equal(mac, loginproto.ClientSum(key, hello.Protocol, hello.Role, challenge)) {
		t.Fatal("client mac")
	}
	proof := hex.EncodeToString(loginproto.NodeSum(key, hello.Protocol, hello.Role, challenge, hello.Nonce))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		t.Fatal(err)
	}
	var ack struct {
		OK bool `json:"ok"`
	}
	if err := wsjson.Read(ctx, ws, &ack); err != nil || !ack.OK {
		t.Fatalf("ack %v %+v", err, ack)
	}
	n := 1
	if mode == "twice" {
		n = 2
	}
	var replies []loginReply
	for i := 1; i <= n; i++ {
		if err := wsjson.Write(ctx, ws, map[string]any{"id": i, "op": "begin"}); err != nil {
			t.Fatal(err)
		}
		var rep struct {
			ID    int    `json:"id"`
			Op    string `json:"op"`
			OK    bool   `json:"ok"`
			URL   string `json:"url"`
			Error string `json:"error"`
		}
		if err := wsjson.Read(ctx, ws, &rep); err != nil {
			t.Fatal(err)
		}
		if rep.ID != i || rep.Op != "begin" {
			t.Fatalf("reply %+v", rep)
		}
		replies = append(replies, loginReply{OK: rep.OK, URL: rep.URL, Error: rep.Error})
	}
	return replies
}

const loginHarness = `
"use strict";
const fs = require("fs");
const resultPath = process.env.RESULT;
const mode = process.env.MODE;
const before = new Set(Object.getOwnPropertyNames(globalThis));
const login = require("./tether-molten-login.cjs");
const logs = [];
const urls = [];
let opens = 0;
let signIns = 0;
console.log = (...a) => { logs.push(a.map(String).join(" ")); };
function note() {
  const leaked = Object.getOwnPropertyNames(globalThis).filter((k) => !before.has(k));
  fs.writeFileSync(resultPath, JSON.stringify({opens, signIns, logs, leaked, urls}));
}
if (mode === "global") {
  note();
  process.exit(0);
}
const engineSrc = fs.readFileSync("engine.js", "utf8");
const found = engineSrc.match(/require\("\.\/tether-molten-login\.cjs"\)\.opening\(t,n\)[\s\S]*?this\.publish\(\);/);
if (!found) {
  fs.writeFileSync(resultPath, JSON.stringify({error: "open line missing"}));
  process.exit(1);
}
const openLine = found[0].replaceAll("this.", "self.");
let seq = 0;
const engine = {
  pendingLogin: null,
  cursorLendsNoSession: mode === "no-session",
  localAgentTokenSource: mode === "xai" ? {kind: "spacex"} : {kind: "cursor"},
  signIn(kind) {
    signIns++;
    seq++;
    const e = {uuid: "u" + seq, challenge: "c" + seq};
    this.pendingLogin = e;
    const t = kind;
    const n = "https://cursor.com/loginDeepControl?challenge=" + e.challenge + "&uuid=" + e.uuid + "&mode=" + t;
    urls.push(n);
    const self = this;
    const fn = new Function("require", "console", "self", "t", "n", "e", openLine);
    fn(require, console, self, t, n, e);
    note();
  },
  openUrl() { opens++; note(); },
  publish() {}
};
note();
login.attach(engine);
`

func TestHostTokenDelivered(t *testing.T) {
	snippet, err := os.ReadFile(filepath.Join("features", "tokendeliver", "testdata", "host-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	f := tokendeliver.Feature()
	f.Bind("ws://127.0.0.1:9/molten-login", bytes.Repeat([]byte{0x11}, 32))
	patched, err := f.Transform(tokendeliver.HostRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte(`let s=Tv(r,jh);if(s!==void 0){Cf?.store(s);return}`)
	if bytes.Count(patched, needle) != 1 || bytes.Count(patched, []byte("Cf?.store(s)")) != 1 {
		t.Fatal("original store call was not kept once")
	}
	if !bytes.Contains(patched, []byte(`require("./tether-token-deliver.cjs").attach(function(s)`)) || !bytes.Contains(patched, []byte(`throw new Error("no-store")`)) || bytes.Contains(patched, []byte("overrideAccessToken")) {
		t.Fatal("host transform")
	}
	script, err := f.Transform(tokendeliver.ScriptRel, nil)
	if err != nil || regexp.MustCompile(`globalThis\s*(?:[.\[][^\n;]*\s*=\s*|=\s*)`).Match(script) || bytes.Contains(script, []byte("overrideAccessToken")) {
		t.Fatal("host script")
	}
	rep, res, out := runHostDeliver(t, "ok", "fake-access", "fake-refresh", "new@example.com", "Google")
	if !rep.OK || rep.Error != "" || len(res.Calls) != 1 || res.Calls[0].Access != "fake-access" || res.Calls[0].Refresh != "fake-refresh" || !res.Calls[0].HasAccount || res.Calls[0].Email != "new@example.com" || res.Calls[0].SignUp != "Google" {
		t.Fatalf("reply %+v result %+v\n%s", rep, res, out)
	}
	if len(res.Leaked) != 0 || strings.Contains(out, "overrideAccessToken") {
		t.Fatalf("leaked %v\n%s", res.Leaked, out)
	}
}

func TestHostDeliverJktMustBeGone(t *testing.T) {
	_, res, out := runHostDeliver(t, "jkt", "fake-access", "fake-refresh", "", "")
	if res.Jkt != "" {
		t.Fatalf("jkt %q\n%s", res.Jkt, out)
	}
}

func TestHostDeliverKeyResidueReported(t *testing.T) {
	rep, res, out := runHostDeliver(t, "residue", "fake-access", "fake-refresh", "", "")
	if !rep.OK || res.Jkt != "" || !res.KeyLeft {
		t.Fatalf("reply %+v result %+v", rep, res)
	}
	if strings.Contains(out, hostResidue) || strings.Contains(rep.Raw, hostResidue) || strings.Contains(string(mustResult(t, res)), hostResidue) {
		t.Fatal("key value left the script")
	}
}

func TestHostTokenDeliverRejected(t *testing.T) {
	rep, res, _ := runHostDeliver(t, "reject", "fake-access", "fake-refresh", "", "")
	if rep.OK || len(res.Calls) != 0 || !strings.Contains(rep.Error, "refused:") {
		t.Fatalf("reject %+v calls %d", rep, len(res.Calls))
	}
	rt, rts, _ := runHostDeliver(t, "rt", "fake-access", LoginShape().DeviceBoundRefreshPrefix+strings.Repeat("a", 24), "", "")
	if rt.OK || len(rts.Calls) != 0 || !strings.Contains(rt.Error, "refused:") {
		t.Fatalf("device-bound refresh %+v calls %d", rt, len(rts.Calls))
	}
	enc := LoginShape().EncryptedPrefix
	er, ers, _ := runHostDeliver(t, "enc", enc+"abc", "fake-refresh", "", "")
	if er.OK || len(ers.Calls) != 0 || !strings.Contains(er.Error, "refused:") {
		t.Fatalf("encrypted access %+v calls %d", er, len(ers.Calls))
	}
	rr, rrs, _ := runHostDeliver(t, "enc", "fake-access", enc+"abc", "", "")
	if rr.OK || len(rrs.Calls) != 0 || !strings.Contains(rr.Error, "refused:") {
		t.Fatalf("encrypted refresh %+v calls %d", rr, len(rrs.Calls))
	}
}

func TestHostDeliverCfLate(t *testing.T) {
	rep, res, out := runHostDeliver(t, "loader", "fake-access", "fake-refresh", "late@example.com", "")
	if !rep.OK || len(res.Calls) != 1 || !res.Calls[0].HasAccount || res.Calls[0].Email != "late@example.com" || res.Calls[0].SignUp != "unknown" {
		t.Fatalf("reply %+v result %+v\n%s", rep, res, out)
	}
	rep, res, out = runHostDeliver(t, "loader-null", "fake-access", "fake-refresh", "", "")
	if rep.OK || len(res.Calls) != 0 || !strings.Contains(rep.Error, "refused: no-store") {
		t.Fatalf("null Cf %+v calls %d\n%s", rep, len(res.Calls), out)
	}
}

const hostResidue = "residue-key-value"

type hostReply struct {
	OK    bool
	Error string
	Raw   string
}

type hostCall struct {
	Access     string `json:"access"`
	Refresh    string `json:"refresh"`
	Email      string `json:"email"`
	SignUp     string `json:"signUp"`
	HasAccount bool   `json:"hasAccount"`
}

type hostResult struct {
	Calls   []hostCall `json:"calls"`
	Jkt     string     `json:"jkt"`
	KeyLeft bool       `json:"keyLeft"`
	Leaked  []string   `json:"leaked"`
	Error   string     `json:"error"`
}

func mustResult(t *testing.T, res hostResult) []byte {
	t.Helper()
	b, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func runHostDeliver(t *testing.T, mode, access, refresh, email, signup string) (hostReply, hostResult, string) {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node.js not installed")
	}
	key := bytes.Repeat([]byte{0x5b}, 32)
	got := make(chan hostReply, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
		if err != nil {
			return
		}
		defer ws.Close(websocket.StatusNormalClosure, "")
		got <- hostHandshake(t, ws, key, access, refresh, email, signup)
	}))
	defer srv.Close()
	dir := t.TempDir()
	f := tokendeliver.Feature()
	f.Bind("ws"+strings.TrimPrefix(srv.URL, "http")+"/molten-login", key)
	script, err := f.Transform(tokendeliver.ScriptRel, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tether-token-deliver.cjs"), script, 0o600); err != nil {
		t.Fatal(err)
	}
	harness := hostHarness
	if mode == "loader" || mode == "loader-null" {
		harness = hostLoaderHead + tokendeliver.HostLoader + hostLoaderTail
		if !strings.Contains(harness, tokendeliver.HostLoader) {
			t.Fatal("host loader was not spliced")
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "harness.js"), []byte(harness), 0o600); err != nil {
		t.Fatal(err)
	}
	resultPath := filepath.Join(dir, "result.json")
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, "harness.js")
	cmd.Dir = dir
	env := []string{"RESULT=" + resultPath, "MODE=" + mode}
	if mode == "residue" {
		env = append(env, "KEYVAL="+hostResidue)
	}
	if mode == "jkt" || mode == "ok" {
		env = append(env, "JKT=jkt-was-here", "KEYVAL=key-was-here", "OLD_REFRESH=old-refresh")
	}
	if mode == "reject" {
		env = append(env, "ATTACH=0")
	}
	if mode == "loader-null" {
		env = append(env, "CF_STAYS_NULL=1")
	}
	cmd.Env = append(os.Environ(), env...)
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var rep hostReply
	select {
	case rep = <-got:
	case <-ctx.Done():
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		t.Fatalf("no host reply\n%s", output.String())
	}
	time.Sleep(200 * time.Millisecond)
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	raw, err := os.ReadFile(resultPath)
	if err != nil {
		t.Fatalf("result: %v\n%s", err, output.String())
	}
	var res hostResult
	if json.Unmarshal(raw, &res) != nil {
		time.Sleep(50 * time.Millisecond)
		raw, err = os.ReadFile(resultPath)
		if err != nil || json.Unmarshal(raw, &res) != nil {
			t.Fatalf("result %q: %v\n%s", raw, err, output.String())
		}
	}
	if res.Error != "" {
		t.Fatal(res.Error)
	}
	if mode == "residue" && (strings.Contains(string(raw), hostResidue) || strings.Contains(output.String(), hostResidue) || strings.Contains(rep.Raw, hostResidue)) {
		t.Fatal("key value left the script")
	}
	return rep, res, output.String()
}

func hostHandshake(t *testing.T, ws *websocket.Conn, key []byte, access, refresh, email, signup string) hostReply {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	challenge := hex.EncodeToString(raw)
	if err := wsjson.Write(ctx, ws, map[string]string{"challenge": challenge}); err != nil {
		t.Fatal(err)
	}
	var hello struct {
		HMAC     string `json:"hmac"`
		Nonce    string `json:"nonce"`
		Protocol int    `json:"protocol"`
		Role     string `json:"role"`
	}
	if err := wsjson.Read(ctx, ws, &hello); err != nil {
		t.Fatal(err)
	}
	if hello.Role != "host" || hello.Protocol != adapters.MoltenLoginProtocol {
		t.Fatalf("hello %+v", hello)
	}
	mac, err := hex.DecodeString(hello.HMAC)
	if err != nil || !hmac.Equal(mac, loginproto.ClientSum(key, hello.Protocol, hello.Role, challenge)) {
		t.Fatal("client mac")
	}
	proof := hex.EncodeToString(loginproto.NodeSum(key, hello.Protocol, hello.Role, challenge, hello.Nonce))
	if err := wsjson.Write(ctx, ws, map[string]any{"ok": true, "proof": proof}); err != nil {
		t.Fatal(err)
	}
	var ack struct {
		OK bool `json:"ok"`
	}
	if err := wsjson.Read(ctx, ws, &ack); err != nil || !ack.OK {
		t.Fatalf("ack %v %+v", err, ack)
	}
	payload := map[string]any{"access": access, "refresh": refresh}
	if email != "" {
		payload["email"] = email
		if signup == "" {
			signup = "unknown"
		}
		payload["signUpType"] = signup
	}
	if err := wsjson.Write(ctx, ws, map[string]any{
		"id": 1, "op": "session.deliver",
		"payload": payload,
	}); err != nil {
		t.Fatal(err)
	}
	_, data, err := ws.Read(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var rep struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal(data, &rep); err != nil {
		t.Fatalf("reply %q: %v", data, err)
	}
	return hostReply{OK: rep.OK, Error: rep.Error, Raw: string(data)}
}

const hostHarness = `
"use strict";
const fs = require("fs");
const resultPath = process.env.RESULT;
const before = new Set(Object.getOwnPropertyNames(globalThis));
const deliver = require("./tether-token-deliver.cjs");
const calls = [];
let jkt = process.env.JKT || "";
let key = process.env.KEYVAL || "";
const oldRefresh = process.env.OLD_REFRESH || "";
function dump() {
  const leaked = Object.getOwnPropertyNames(globalThis).filter((k) => !before.has(k));
  const tmp = resultPath + ".tmp";
  fs.writeFileSync(tmp, JSON.stringify({calls, jkt, keyLeft: key !== "", leaked}));
  fs.renameSync(tmp, resultPath);
}
function store(s) {
  calls.push({
    access: s && s.accessToken,
    refresh: s && s.refreshToken,
    email: s && s.account && s.account.email,
    signUp: s && s.account && s.account.signUpType,
    hasAccount: !!(s && s.account),
  });
  if (jkt !== "" && s && s.refreshToken !== oldRefresh) {
    jkt = "";
    key = "";
  }
  dump();
}
if (process.env.ATTACH !== "0") deliver.attach(store);
setInterval(dump, 50);
dump();
`

const hostLoaderHead = `
"use strict";
const fs = require("fs");
const resultPath = process.env.RESULT;
const before = new Set(Object.getOwnPropertyNames(globalThis));
const calls = [];
function dump() {
  const leaked = Object.getOwnPropertyNames(globalThis).filter((k) => !before.has(k));
  const tmp = resultPath + ".tmp";
  fs.writeFileSync(tmp, JSON.stringify({calls, jkt: "", keyLeft: false, leaked}));
  fs.renameSync(tmp, resultPath);
}
function store(s) {
  calls.push({
    access: s && s.accessToken,
    refresh: s && s.refreshToken,
    email: s && s.account && s.account.email,
    signUp: s && s.account && s.account.signUpType,
    hasAccount: !!(s && s.account),
  });
  dump();
}
var Cf = null;
`

const hostLoaderTail = `
if (process.env.CF_STAYS_NULL !== "1") setTimeout(function () { Cf = {store: store}; }, 0);
setInterval(dump, 50);
dump();
`
