package web

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/protocol"
)

func get(t *testing.T, h http.Handler, method, path string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, "http://100.64.0.9:7420"+path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestServesTheShellWithItsHeaders(t *testing.T) {
	h := Handler()
	for path, ctype := range map[string]string{
		"/":                       "text/html",
		"/install":                "text/html",
		"/install.html":           "text/html",
		"/sw.js":                  "text/javascript",
		"/manifest.webmanifest":   "application/manifest+json",
		"/app/app.js":             "text/javascript",
		"/app/sign.js":            "text/javascript",
		"/app/style.css":          "text/css",
		"/app/controls.css":       "text/css",
		"/app/icons/icon-192.png": "image/png",
	} {
		rec := get(t, h, http.MethodGet, path)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), ctype) {
			t.Fatalf("%s: %d %s", path, rec.Code, rec.Header().Get("Content-Type"))
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'") || rec.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: security headers %v", path, rec.Header())
		}
	}
	for _, path := range []string{"/app/", "/app", "/nope", "/../web.go", "/web.go", "/app/../web.go"} {
		if rec := get(t, h, http.MethodGet, path); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	if rec := get(t, h, http.MethodPost, "/"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /: %d", rec.Code)
	}
	etag := get(t, h, http.MethodGet, "/app/app.js").Header().Get("ETag")
	if rec := get(t, h, http.MethodGet, "/app/app.js", "If-None-Match", etag); etag == "" || rec.Code != http.StatusNotModified {
		t.Fatalf("revalidation: %q %d", etag, rec.Code)
	}
}

// The relay's origin serves the same files under its own name, a CSP that
// only lets the page talk to the relay, HSTS for the relay's host alone and
// /config.json; the tailnet origin has neither of the last two.
func TestRelayOriginServesTheShellWithItsOwnHeaders(t *testing.T) {
	h := RelayHandler("Relay.Example.com")
	for _, path := range []string{"/", "/sw.js", "/app/app.js", "/app/e2e.js", "/manifest.webmanifest", "/config.json"} {
		rec := get(t, h, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if got := rec.Header().Get("Strict-Transport-Security"); got != "max-age=31536000" {
			t.Fatalf("%s: HSTS %q", path, got)
		}
		csp := rec.Header().Get("Content-Security-Policy")
		if !strings.Contains(csp, "connect-src 'self' wss://relay.example.com;") || strings.Contains(csp, "ws:;") || strings.Contains(csp, " wss:;") {
			t.Fatalf("%s: CSP %q", path, csp)
		}
	}
	var cfg struct {
		Relay bool   `json:"relay"`
		Host  string `json:"host"`
	}
	rec := get(t, h, http.MethodGet, "/config.json")
	if err := json.Unmarshal(rec.Body.Bytes(), &cfg); err != nil || !cfg.Relay || cfg.Host != "relay.example.com" {
		t.Fatalf("config.json: %v %s", err, rec.Body)
	}
	if !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("config.json headers: %v", rec.Header())
	}
	var m struct {
		Name      string `json:"name"`
		ShortName string `json:"short_name"`
		Icons     []any  `json:"icons"`
	}
	rec = get(t, h, http.MethodGet, "/manifest.webmanifest")
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil || m.Name != "tether（外网）" || m.ShortName == "tether" || len(m.Icons) != 2 {
		t.Fatalf("relay manifest: %v %s", err, rec.Body)
	}
	if a, b := get(t, h, http.MethodGet, "/manifest.webmanifest").Header().Get("ETag"), get(t, Handler(), http.MethodGet, "/manifest.webmanifest").Header().Get("ETag"); a == b {
		t.Fatal("the two manifests share an ETag")
	}
	if rec := get(t, h, http.MethodPost, "/config.json"); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /config.json: %d", rec.Code)
	}
	for _, path := range []string{"/relay/v1/node", "/healthz", "/nope", "/app/"} {
		if rec := get(t, h, http.MethodGet, path); rec.Code != http.StatusNotFound {
			t.Fatalf("%s: %d", path, rec.Code)
		}
	}
	tail := Handler()
	if rec := get(t, tail, http.MethodGet, "/config.json"); rec.Code != http.StatusNotFound {
		t.Fatalf("tailnet /config.json: %d", rec.Code)
	}
	if rec := get(t, tail, http.MethodGet, "/"); rec.Header().Get("Strict-Transport-Security") != "" {
		t.Fatal("the tailnet origin is plain http: no HSTS")
	}
}

// The shell carries a version made of its content: index.html, sw.js and
// every module import name it; an /app/ file asked for with it may be
// cached for good, anything else is revalidated; and index.html says
// which origin serves it.
func TestShellIsVersionedByContent(t *testing.T) {
	if !regexp.MustCompile(`^[0-9a-f]{10}$`).MatchString(Version) {
		t.Fatalf("version %q", Version)
	}
	// the headers the package writes are in the version: a changed CSP is
	// a new shell, or the worker would keep the old one with the files
	if version(served...) != Version {
		t.Fatal("the version does not come from the files and the headers")
	}
	for i := range served {
		changed := slices.Clone(served)
		changed[i] += " changed"
		if version(changed...) == Version {
			t.Fatalf("the version ignores %q", served[i])
		}
	}
	h := Handler()
	html := get(t, h, http.MethodGet, "/").Body.String()
	for _, want := range []string{`/app/style.css?v=` + Version, `/app/app.js?v=` + Version, `rel="modulepreload" href="/app/e2e.js?v=` + Version, `<meta name="tether-origin" content="direct">`} {
		if !strings.Contains(html, want) {
			t.Fatalf("index.html lacks %s:\n%s", want, html)
		}
	}
	sw := get(t, h, http.MethodGet, "/sw.js").Body.String()
	if !strings.Contains(sw, `const V = "`+Version+`";`) {
		t.Fatalf("sw.js lacks the version:\n%s", sw)
	}
	// every module and style is in the worker's shell under its versioned
	// address, and no module imports a sibling without the version
	unversioned := regexp.MustCompile(`(?:from|import)\s*\(?\s*["']\./[^"'?]+["']`)
	var modules int
	_ = fs.WalkDir(files, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !(strings.HasSuffix(p, ".js") || strings.HasSuffix(p, ".css")) {
			return err
		}
		modules++
		if !strings.Contains(sw, `"/`+p+`",`) {
			t.Errorf("sw.js does not keep /%s", p)
		}
		raw, _ := files.ReadFile(p)
		body := get(t, h, http.MethodGet, "/"+p).Body.String()
		if strings.HasSuffix(p, ".js") {
			if m := unversioned.FindString(body); m != "" {
				t.Errorf("/%s imports without the version: %s", p, m)
			}
			if n := len(unversioned.FindAllString(string(raw), -1)); n != strings.Count(body, `?v=`+Version+`"`) {
				t.Errorf("/%s: %d imports, served with %d versioned", p, n, strings.Count(body, `?v=`+Version+`"`))
			}
		}
		return nil
	})
	if modules < 8 {
		t.Fatalf("%d modules and styles", modules)
	}
	for _, body := range []string{html, sw, get(t, h, http.MethodGet, "/app/app.js").Body.String()} {
		if strings.Contains(body, "@@") {
			t.Fatal("a token was left in")
		}
	}
	for path, want := range map[string]string{
		"/":                           "no-cache",
		"/sw.js":                      "no-cache",
		"/sw.js?v=" + Version:         "no-cache",
		"/manifest.webmanifest":       "no-cache",
		"/app/app.js":                 "no-cache",
		"/app/app.js?v=old":           "no-cache",
		"/app/app.js?v=" + Version:    "public, max-age=31536000, immutable",
		"/app/style.css?v=" + Version: "public, max-age=31536000, immutable",
		"/app/icons/icon-192.png":     "no-cache",
	} {
		if got := get(t, h, http.MethodGet, path).Header().Get("Cache-Control"); got != want {
			t.Fatalf("%s: Cache-Control %q, want %q", path, got, want)
		}
	}
	relay := RelayHandler("relay.example.com")
	if html := get(t, relay, http.MethodGet, "/").Body.String(); !strings.Contains(html, `<meta name="tether-origin" content="relay">`) || !strings.Contains(html, `?v=`+Version) {
		t.Fatalf("relay index.html:\n%s", html)
	}
	if got := get(t, relay, http.MethodGet, "/config.json").Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("config.json: %q", got)
	}
	if got := get(t, relay, http.MethodGet, "/app/app.js?v="+Version).Header().Get("Cache-Control"); got != "public, max-age=31536000, immutable" {
		t.Fatalf("relay app.js: %q", got)
	}
}

// The vendored tweetnacl-js is the npm 1.0.3 release byte for byte.
func TestVendoredTweetNaClIsThePinnedRelease(t *testing.T) {
	raw, err := files.ReadFile("app/vendor/tweetnacl-1.0.3/nacl-fast.min.js")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != "3ec535c004aeeb225785d8e93fb33bf99f52e399bd7dfc01969b5629baea5131" {
		t.Fatalf("nacl-fast.min.js changed: %s", got)
	}
	if _, err := files.ReadFile("app/vendor/tweetnacl-1.0.3/LICENSE"); err != nil {
		t.Fatal("the license travels with the library")
	}
}

// Every file the page and the service worker name is embedded.
func TestShellReferencesExist(t *testing.T) {
	h := Handler()
	var refs []string
	for _, f := range []string{"index.html", "sw.js", "manifest.webmanifest"} {
		raw, _ := files.ReadFile(f)
		for _, m := range regexp.MustCompile(`["'](/(?:app/[^"']+|manifest\.webmanifest|sw\.js))["']`).FindAllStringSubmatch(string(raw), -1) {
			refs = append(refs, m[1])
		}
	}
	if len(refs) < 8 {
		t.Fatalf("found only %v", refs)
	}
	for _, r := range refs {
		if rec := get(t, h, http.MethodGet, r); rec.Code != http.StatusOK {
			t.Fatalf("%s is referenced but not served (%d)", r, rec.Code)
		}
	}
	app, _ := files.ReadFile("app/app.js")
	if strings.Contains(string(app), "innerHTML") || strings.Contains(string(app), "style:") {
		t.Fatal("app.js must place node data with textContent and keep styles in style.css (CSP)")
	}
}

// Every script the page loads parses. One that does not never runs, and the
// page stays on its first line ("加载中") with nothing on it saying why.
func TestPageScriptsParse(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the parse check runs where it is")
	}
	dir := t.TempDir()
	checked := 0
	err = fs.WalkDir(files, "app", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".js") || strings.HasPrefix(p, "app/vendor/") {
			return err
		}
		raw, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		// the page's scripts are modules; node reads a module by its extension
		tmp := filepath.Join(dir, strings.ReplaceAll(strings.TrimPrefix(p, "app/"), "/", "_")+".mjs")
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			return err
		}
		if out, err := exec.Command(nodeBin, "--check", tmp).CombinedOutput(); err != nil {
			t.Errorf("%s does not parse:\n%s", p, out)
		}
		checked++
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 10 {
		t.Fatalf("checked only %d scripts", checked)
	}
}

// The pairing code's decoder is a quarter of a megabyte that scans once: the
// worker fetches it when it is first asked for, not with every shell version.
func TestServiceWorkerFetchesTheDecoderLazily(t *testing.T) {
	sw, err := files.ReadFile("sw.js")
	if err != nil {
		t.Fatal(err)
	}
	block := func(name string) string {
		m := regexp.MustCompile(`(?s)const ` + name + ` = \[(.*?)\];`).FindSubmatch(sw)
		if m == nil {
			t.Fatalf("sw.js has no %s", name)
		}
		return string(m[1])
	}
	if strings.Contains(block("VERSIONED"), "jsQR") {
		t.Error("the decoder is installed with the shell: every new version downloads it again")
	}
	if !strings.Contains(block("LAZY"), `"/app/vendor/jsqr-1.4.0/jsQR.js",`) {
		t.Error("the decoder is not in the worker's lazy list")
	}
	if !regexp.MustCompile(`SHELL_URLS = new Set\(\[\.\.\.SHELL, \.\.\.LAZY`).Match(sw) {
		t.Error("the lazy files are not kept once fetched: the worker would not serve them from its cache")
	}
}

const checkScript = `
import { createRequire } from "node:module";
import { pathToFileURL } from "node:url";
const require = createRequire(import.meta.url);
const [naclPath, signPath] = process.argv.slice(2);
globalThis.nacl = require(naclPath);
const { signRequest, canonicalJSON, sha256, hex } = await import(pathToFileURL(signPath).href);
const kp = nacl.sign.keyPair.fromSeed(Uint8Array.from({ length: 32 }, (_, i) => i + 1));
const args = {
  zeta: 1,
  text: "继续 <b>&amp;</b> \u2028 \u2029 \"q\" \\ \n\t\u0001\b\f emoji 😀",
  alpha: [3, 1.5, -2, 1e21, 0.000001, 1e-7, 123456789012345680000, 9007199254740993, true, false, null],
  nested: { b: { y: 2, x: 1 }, a: "z", "é": 1, "Z": 0, "": "empty key" },
  lone: "a\ud800b",
  skipped: undefined,
};
const req = { kind: "req", v: 2, node: "dev_NODE", id: "r1", ts: 1800000000000, nonce: "n-1-0123456789abcdef", device: "dev_TEST", action: "conversation.send", args };
req.sig = signRequest(req, kp.secretKey);
const enc = new TextEncoder();
process.stdout.write(JSON.stringify({
  pub: Buffer.from(kp.publicKey).toString("base64"),
  req: JSON.stringify(req),
  canon: canonicalJSON(args),
  sha: { empty: hex(sha256(new Uint8Array(0))), abc: hex(sha256(enc.encode("abc"))), long: hex(sha256(enc.encode("a".repeat(1000)))), block: hex(sha256(enc.encode("a".repeat(55)))) },
}));
`

// The browser signs exactly what the node verifies: run sign.js under node
// and check the request with the Go verifier.
func TestBrowserSigningMatchesTheNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS signing check runs where it is")
	}
	script := filepath.Join(t.TempDir(), "sign_check.mjs")
	if err := os.WriteFile(script, []byte(checkScript), 0o600); err != nil {
		t.Fatal(err)
	}
	nacl, _ := filepath.Abs(filepath.Join("app", "vendor", "tweetnacl-1.0.3", "nacl-fast.min.js"))
	sign, _ := filepath.Abs(filepath.Join("app", "sign.js"))
	out, err := exec.Command(nodeBin, script, nacl, sign).Output()
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	var got struct {
		Pub   string            `json:"pub"`
		Req   string            `json:"req"`
		Canon string            `json:"canon"`
		SHA   map[string]string `json:"sha"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}
	for name, input := range map[string]string{"empty": "", "abc": "abc", "long": strings.Repeat("a", 1000), "block": strings.Repeat("a", 55)} {
		sum := sha256.Sum256([]byte(input))
		if got.SHA[name] != hex.EncodeToString(sum[:]) {
			t.Fatalf("sha256(%s): js %s", name, got.SHA[name])
		}
	}
	var req protocol.Request
	if err := json.Unmarshal([]byte(got.Req), &req); err != nil {
		t.Fatal(err)
	}
	var v any
	if err := json.Unmarshal(req.Args, &v); err != nil {
		t.Fatal(err)
	}
	goCanon, _ := json.Marshal(v)
	if string(goCanon) != got.Canon {
		t.Fatalf("canonical args differ\n go: %s\n js: %s", goCanon, got.Canon)
	}
	pub, err := identity.DecodePublic(got.Pub)
	if err != nil {
		t.Fatal(err)
	}
	sig, _ := base64.StdEncoding.DecodeString(req.Sig)
	if err := req.Validate(); err != nil || !identity.Verify(pub, req.SigningBytes(), sig) {
		t.Fatalf("the node rejects the browser's signature (validate %v)", err)
	}
}
