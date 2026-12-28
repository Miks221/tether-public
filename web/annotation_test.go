package web

import (
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
)

func TestAnnotationPoliciesVersionTheShell(t *testing.T) {
	// The service worker caches HTML with its headers, including the style pins.
	for name, policy := range map[string]string{"direct": csp, "relay": relayCSP} {
		if !slices.Contains(served, policy) {
			t.Errorf("%s CSP missing from shell version inputs", name)
		}
	}
}

func TestAnnotationStylesAreHashRestricted(tester *testing.T) {
	for _, origin := range []struct {
		name    string
		handler http.Handler
		connect string
	}{
		{"direct", Handler(), "'self' ws: wss:"},
		{"relay", RelayHandler("relay.example.com"), "'self' wss://relay.example.com"},
	} {
		tester.Run(origin.name, func(tester *testing.T) {
			expected := map[string]string{
				"default-src":     "'none'",
				"script-src":      "'self'",
				"style-src":       "'self'",
				"style-src-elem":  "'self' 'sha256-OUoShR0c3lqWNHEaHdorwfYnp/0EJHI/7QhTEUtan9w=' 'sha256-62lPaUtpvg47KrxPOXYc0Ki8fkE6PNsbY5I9DpyEwZ4=' 'sha256-ZzewhgBFITQeUHvM5w6+OEK1cxiNvPd1ERZK8Kga1C8='",
				"font-src":        "'self'",
				"img-src":         "'self' data: blob:",
				"connect-src":     origin.connect,
				"frame-src":       "'self'",
				"manifest-src":    "'self'",
				"worker-src":      "'self'",
				"base-uri":        "'none'",
				"form-action":     "'none'",
				"frame-ancestors": "'none'",
			}
			for _, resource := range []string{"/", "/?ui=classic", "/?ui=tone", "/sw.js", "/app/app.js", "/app/style.css"} {
				response := get(tester, origin.handler, http.MethodGet, resource)
				if response.Code != http.StatusOK {
					tester.Fatalf("%s: status %d", resource, response.Code)
				}
				policy := response.Header().Get("Content-Security-Policy")
				actual := make(map[string]string)
				for _, directive := range strings.Split(policy, ";") {
					fields := strings.Fields(directive)
					if len(fields) < 2 {
						tester.Fatalf("%s: malformed CSP directive %q", resource, directive)
					}
					if _, exists := actual[fields[0]]; exists {
						tester.Fatalf("%s: duplicate CSP directive %q", resource, fields[0])
					}
					actual[fields[0]] = strings.Join(fields[1:], " ")
				}
				if !maps.Equal(actual, expected) {
					tester.Fatalf("%s: CSP changed beyond the pinned annotation styles: %s", resource, policy)
				}
			}
		})
	}
}

func TestPreviewSandbox(t *testing.T) {
	for _, handler := range []http.Handler{Handler(), RelayHandler("relay.example.com")} {
		response := get(t, handler, http.MethodGet, "/app/preview.html")
		policy := response.Header().Get("Content-Security-Policy")
		if response.Code != http.StatusOK || response.Header().Get("X-Frame-Options") != "SAMEORIGIN" || policy != previewCSP || strings.Contains(policy, "allow-same-origin") {
			t.Fatalf("preview policy: %s", policy)
		}
		for _, clause := range []string{"sandbox allow-scripts;", "default-src 'none'", "connect-src 'none'", "frame-src 'none'", "frame-ancestors 'self'", "form-action 'none'"} {
			if !strings.Contains(policy, clause) {
				t.Fatalf("missing %s", clause)
			}
		}
	}
}
