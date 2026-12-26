package web

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// The vendored jsQR is the npm 1.4.0 release's dist/jsQR.js byte for byte,
// and its license travels with it. (The release is Apache-2.0; its tarball
// has sha512-dxLob7q6… and shasum 8efb8d0a….)
func TestVendoredJSQRIsThePinnedRelease(t *testing.T) {
	raw, err := files.ReadFile("app/vendor/jsqr-1.4.0/jsQR.js")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != "bc40c8a15196236b2314db0856f72ca0b49980cd5413b8c852a7349f5fee0859" {
		t.Fatalf("jsQR.js changed: %s", got)
	}
	license, err := files.ReadFile("app/vendor/jsqr-1.4.0/LICENSE")
	if err != nil {
		t.Fatal("the license travels with the library")
	}
	lsum := sha256.Sum256(license)
	if got := hex.EncodeToString(lsum[:]); got != "c6596eb7be8581c18be736c846fb9173b69eccf6ef94c5135893ec56bd92ba08" {
		t.Fatalf("LICENSE changed: %s", got)
	}
	// nothing in it reaches the network, runs code from text or touches the page
	for _, bad := range []string{"fetch(", "XMLHttpRequest", "WebSocket", "eval(", "new Function", "importScripts", "document.", "localStorage", "indexedDB", "postMessage", "Worker("} {
		if strings.Contains(string(raw), bad) {
			t.Errorf("jsQR.js uses %s", bad)
		}
	}
}

// The scan module's plain functions: what each camera failure says, which
// scanned texts are pairing links, and how a frame is sized for decoding.
func TestPWAScanHelpers(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS scan checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "scan.mjs"))
	scan, _ := filepath.Abs(filepath.Join("app", "scan.js"))
	relay, _ := filepath.Abs(filepath.Join("app", "relay.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, scan, relay).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node scan.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		Kinds map[string]string `json:"kinds"`
		Texts map[string]string `json:"texts"`
		Links []bool            `json:"links"`
		Sizes [][2]int          `json:"sizes"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}
	wantKinds := map[string]string{
		"NotAllowedError":         "denied",
		"SecurityError":           "denied",
		"NotFoundError":           "none",
		"OverconstrainedError":    "none",
		"NotReadableError":        "busy",
		"AbortError":              "busy",
		"TrackStartError":         "busy",
		"TypeError":               "other",
		"something-unheard-of":    "other",
		"no-secure-context":       "insecure",
		"no-media-devices-object": "unsupported",
	}
	if !reflect.DeepEqual(got.Kinds, wantKinds) {
		t.Fatalf("camera failure kinds:\n got %v\nwant %v", got.Kinds, wantKinds)
	}
	// every kind has its own sentence, and the ones a person can act on say what to do (a sentence is
	// not shared by two kinds)
	seen := map[string]bool{}
	for kind, text := range got.Texts {
		if text == "" || seen[text] {
			t.Errorf("%s: the sentence %q is empty or shared", kind, text)
		}
		seen[text] = true
	}
	if !strings.Contains(got.Texts["denied"], "设置") || !strings.Contains(got.Texts["denied"], "粘贴") {
		t.Errorf("the denied sentence should say where to allow the camera and that pasting works: %q", got.Texts["denied"])
	}
	if !strings.Contains(got.Texts["insecure"], "https") {
		t.Errorf("the insecure sentence should name https: %q", got.Texts["insecure"])
	}
	if !reflect.DeepEqual(got.Links, []bool{true, true, false, false, false, false, false}) {
		t.Fatalf("pairing link judgement: %v", got.Links)
	}
	wantSizes := [][2]int{{960, 540}, {540, 960}, {640, 480}, {960, 960}, {0, 0}}
	if !reflect.DeepEqual(got.Sizes, wantSizes) {
		t.Fatalf("frame sizes %v, want %v", got.Sizes, wantSizes)
	}
}
