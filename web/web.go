// Package web is the phone PWA, embedded in the binary and served by the
// node's tailnet entry and by the relay: / (index.html), /sw.js,
// /manifest.webmanifest and /app/*; on the relay's origin also
// /config.json, which tells the page where it is. There is no build step;
// the files here are what browsers get, apart from the shell's version:
// Version, made of the files' content, replaces @@v@@ in index.html and
// sw.js and goes onto every module import, so that an /app/ file with the
// current version in its address may be cached for good (a new version is
// a new set of addresses) while / and /sw.js are revalidated every time.
// index.html also says which origin serves it (@@origin@@: "direct" or
// "relay"), so the page does not ask /config.json first.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
)

//go:embed index.html install.html sw.js manifest.webmanifest app
var files embed.FS

// The two overlay versions differ only in the marker scale transition.
// Keep both pins alongside the common cursor style for mixed desktop versions.
const browserAnnotationStyles = "'self' 'sha256-OUoShR0c3lqWNHEaHdorwfYnp/0EJHI/7QhTEUtan9w=' 'sha256-62lPaUtpvg47KrxPOXYc0Ki8fkE6PNsbY5I9DpyEwZ4=' 'sha256-ZzewhgBFITQeUHvM5w6+OEK1cxiNvPd1ERZK8Kga1C8='"

const csp = "default-src 'none'; script-src 'self'; style-src 'self'; style-src-elem " + browserAnnotationStyles + "; font-src 'self'; img-src 'self' data: blob:; connect-src 'self' ws: wss:; frame-src 'self'; manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// relayCSP is csp on the relay's origin, where the page talks to the relay
// alone (design D9); %s is the relay's host.
const relayCSP = "default-src 'none'; script-src 'self'; style-src 'self'; style-src-elem " + browserAnnotationStyles + "; font-src 'self'; img-src 'self' data: blob:; connect-src 'self' wss://%s; frame-src 'self'; manifest-src 'self'; worker-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// relayName and relayShortName are the app's names on the relay's origin,
// apart from the tailnet one on a home screen.
const (
	relayName      = "tether（外网）"
	relayShortName = "tether 外网"
)

// hsts is for the relay's host only: the zone has other sites.
const hsts = "max-age=31536000"

const previewCSP = "sandbox allow-scripts; default-src 'none'; script-src 'unsafe-inline'; style-src 'unsafe-inline'; img-src data: blob:; media-src data: blob:; font-src data:; connect-src 'none'; frame-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'self'"

const (
	versionToken = "@@v@@"      // in index.html and sw.js: the shell's version
	originToken  = "@@origin@@" // in index.html: "direct" or "relay"
	// immutable is the Cache-Control of an /app/ file asked for with the
	// current version: browsers and Cloudflare keep it without asking again.
	immutable = "public, max-age=31536000, immutable"
)

// Version is the shell's version: the first 10 hex characters of the
// sha256 over every embedded file, path and body, and over what this
// package writes into the files or their headers (the CSPs, HSTS, the
// relay's names), so a change to any of them is a new version: the
// service worker keeps the shell, headers included, until the version
// changes.
var Version = version(served...)

// fixed is on every answer, with the origin's CSP (and the relay's HSTS).
var fixed = map[string]string{
	"X-Content-Type-Options": "nosniff",
	"Referrer-Policy":        "no-referrer",
	"X-Frame-Options":        "DENY",
}

// served is what this package writes into the files or their headers, in
// the version's hash with the files: a header added here is in it.
var served = func() []string {
	s := []string{csp, relayCSP, previewCSP, hsts, relayName, relayShortName}
	for _, k := range slices.Sorted(maps.Keys(fixed)) {
		s = append(s, k+": "+fixed[k])
	}
	return s
}()

// version is the shell's version with extra as what the package writes in.
func version(extra ...string) string {
	h := sha256.New()
	for _, s := range extra {
		fmt.Fprintf(h, "%s\n", s)
	}
	_ = fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		fmt.Fprintf(h, "%s\n%d\n", p, len(body))
		h.Write(body)
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}

// imports matches a module import of a sibling file, "./name.js", which
// gets the version appended.
var imports = regexp.MustCompile(`(from\s+")\./([A-Za-z0-9_-]+\.js)"`)

var types = map[string]string{
	".html":        "text/html; charset=utf-8",
	".js":          "text/javascript; charset=utf-8",
	".css":         "text/css; charset=utf-8",
	".webmanifest": "application/manifest+json",
	".json":        "application/json",
	".png":         "image/png",
	".woff2":       "font/woff2",
	".txt":         "text/plain; charset=utf-8",
	"":             "text/plain; charset=utf-8", // LICENSE
}

type asset struct {
	body      []byte
	ctype     string
	etag      string
	store     bool // Cache-Control: no-store rather than no-cache
	versioned bool // an /app/ file: immutable when asked for with the current version
}

func newAsset(body []byte, ctype string) asset {
	sum := sha256.Sum256(body)
	return asset{body: body, ctype: ctype, etag: `"` + hex.EncodeToString(sum[:8]) + `"`}
}

// embedded is every embedded file by its path, / being index.html, with
// the version and the origin kind ("direct" or "relay") written in.
func embedded(originKind string) map[string]asset {
	assets := map[string]asset{}
	_ = fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		body, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		switch {
		case p == "index.html" || p == "install.html":
			body = bytes.ReplaceAll(body, []byte(versionToken), []byte(Version))
			body = bytes.ReplaceAll(body, []byte(originToken), []byte(originKind))
		case p == "sw.js":
			body = bytes.ReplaceAll(body, []byte(versionToken), []byte(Version))
		case strings.HasSuffix(p, ".css"):
			body = bytes.ReplaceAll(body, []byte(versionToken), []byte(Version))
		case strings.HasPrefix(p, "app/") && path.Ext(p) == ".js":
			body = imports.ReplaceAll(body, []byte(`${1}./${2}?v=`+Version+`"`))
		}
		ctype, ok := types[path.Ext(p)]
		if !ok {
			ctype = "application/octet-stream"
		}
		a := newAsset(body, ctype)
		a.versioned = strings.HasPrefix(p, "app/")
		assets["/"+p] = a
		return nil
	})
	assets["/"] = assets["/index.html"]
	assets["/install"] = assets["/install.html"]
	return assets
}

// Handler serves the embedded files on the tailnet origin. Anything else,
// directories included, is a 404; only GET and HEAD are answered.
func Handler() http.Handler {
	return serve(embedded("direct"), map[string]string{"Content-Security-Policy": csp})
}

// RelayHandler serves the embedded files on the relay's origin, host: the
// manifest under the relay's name, a CSP that only lets the page talk to
// the relay, HSTS for that host alone, and /config.json.
func RelayHandler(host string) http.Handler {
	host = strings.ToLower(host)
	assets := embedded("relay")
	var m map[string]any
	if err := json.Unmarshal(assets["/manifest.webmanifest"].body, &m); err == nil {
		m["name"], m["short_name"] = relayName, relayShortName
		if body, err := json.MarshalIndent(m, "", "  "); err == nil {
			assets["/manifest.webmanifest"] = newAsset(append(body, '\n'), types[".webmanifest"])
		}
	}
	cfg, _ := json.Marshal(struct {
		Relay bool   `json:"relay"`
		Host  string `json:"host"`
	}{true, host})
	a := newAsset(append(cfg, '\n'), types[".json"])
	a.store = true
	assets["/config.json"] = a
	return serve(assets, map[string]string{
		"Content-Security-Policy":   strings.Replace(relayCSP, "%s", host, 1),
		"Strict-Transport-Security": hsts,
	})
}

func serve(assets map[string]asset, extra map[string]string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		a, ok := assets[r.URL.Path]
		if !ok || strings.HasSuffix(r.URL.Path, "/") && r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		h := w.Header()
		for k, v := range extra {
			h.Set(k, v)
		}
		for k, v := range fixed {
			h.Set(k, v)
		}
		if r.URL.Path == "/app/preview.html" {
			h.Set("Content-Security-Policy", previewCSP)
			h.Set("X-Frame-Options", "SAMEORIGIN")
			h.Set("X-DNS-Prefetch-Control", "off")
		}
		h.Set("Content-Type", a.ctype)
		switch {
		case a.store:
			h.Set("Cache-Control", "no-store")
		case a.versioned && r.URL.Query().Get("v") == Version:
			h.Set("Cache-Control", immutable)
		default:
			h.Set("Cache-Control", "no-cache") // revalidate: an upgrade is picked up at once
		}
		h.Set("ETag", a.etag)
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(a.body))
	})
}
