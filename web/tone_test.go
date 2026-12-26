package web

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"
)

func TestToneFontsAreVersionedAndServed(tester *testing.T) {
	handler := Handler()
	response := get(tester, handler, http.MethodGet, "/app/tone-fonts.css")
	body := response.Body.String()
	if strings.Contains(body, "@@") {
		tester.Fatal("font stylesheet contains an unresolved version")
	}
	fonts := regexp.MustCompile(`url\("\./([^"]+)"\)`).FindAllStringSubmatch(body, -1)
	if len(fonts) != 8 {
		tester.Fatalf("wanted eight local fonts, got %d", len(fonts))
	}
	worker := get(tester, handler, http.MethodGet, "/sw.js").Body.String()
	for _, font := range fonts {
		resource := "/app/" + font[1]
		if !strings.HasSuffix(resource, "?v="+Version) {
			tester.Fatalf("font has no content version: %s", resource)
		}
		fontResponse := get(tester, handler, http.MethodGet, resource)
		if fontResponse.Code != http.StatusOK || fontResponse.Header().Get("Content-Type") != "font/woff2" {
			tester.Fatalf("font not served correctly: %s", resource)
		}
		if !strings.Contains(fontResponse.Header().Get("Cache-Control"), "immutable") {
			tester.Fatalf("font is not immutable: %s", resource)
		}
		if !strings.Contains(worker, `"`+strings.Split(resource, "?")[0]+`"`) {
			tester.Fatalf("font not available offline: %s", resource)
		}
	}
}

func TestToneDistributionIsPinned(tester *testing.T) {
	body, err := files.ReadFile("app/vendor/tone-1.2.0/tone.css")
	if err != nil {
		tester.Fatal(err)
	}
	if len(body) < 100000 || !strings.Contains(string(body), "@layer tone.tokens, tone.base, tone.components, tone.utilities;") {
		tester.Fatal("Tone distribution is missing its component layers")
	}
	if digest := fmt.Sprintf("%x", sha256.Sum256(body)); digest != "9517e40e4c2c7b0fdcfc382bb68a4aa4dc069bd08034e36e586eb0135964d025" {
		tester.Fatalf("Tone CSS differs from the reviewed distribution: %s", digest)
	}
	for _, name := range []string{"LICENSE", "licenses/LICENSE-Inter.txt", "licenses/LICENSE-Instrument-Sans.txt", "licenses/LICENSE-IBM-Plex-Mono.txt"} {
		if license, err := files.ReadFile("app/vendor/tone-1.2.0/" + name); err != nil || len(license) < 500 {
			tester.Fatalf("missing vendor license: %s", name)
		}
	}
}
