package web

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/shortcode"
)

func TestShortcodeFamiliesEmbedded(t *testing.T) {
	body, err := ReadApp("shortcode-families.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := shortcode.Load(body); err != nil {
		t.Fatal(err)
	}
	got, ok := shortcode.Parse("g47xhf hi")
	if !ok || got.Family != "g" || got.Version != "47" || got.Effort != "xhigh" || !got.Fast {
		t.Fatalf("%+v ok=%v", got, ok)
	}
	if _, err := ReadApp("../shortcode-families.json"); err == nil {
		t.Fatal("ReadApp accepted a path")
	}
	h := Handler()
	for path, ctype := range map[string]string{
		"/app/shortcode-families.json": "application/json",
		"/app/shortcode.js":            "text/javascript",
	} {
		rec := get(t, h, http.MethodGet, path)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: %d", path, rec.Code)
		}
		if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, ctype) {
			t.Fatalf("%s: %s", path, got)
		}
	}
	served := get(t, h, http.MethodGet, "/app/shortcode-families.json").Body.Bytes()
	if !bytes.Equal(served, body) {
		t.Fatal("the served family table is not the embedded one")
	}
}

func TestShortcodeJSVectors(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the phone vector check runs where it is")
	}
	abs := func(parts ...string) string {
		p, err := filepath.Abs(filepath.Join(parts...))
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	families := abs("app", "shortcode-families.json")
	vectors := abs("..", "internal", "shortcode", "testdata", "vectors.json")
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, abs("testdata", "shortcode_vectors.mjs"), families, vectors)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node shortcode_vectors.mjs: %v\n%s", err, stderr.String())
	}
	var got []jsCase
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(vectors)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Cases []struct {
			Name string `json:"name"`
			Want jsWant `json:"want"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(doc.Cases) {
		t.Fatalf("node returned %d cases, file has %d", len(got), len(doc.Cases))
	}
	for i, c := range doc.Cases {
		g := got[i]
		if g.Name != c.Name {
			t.Fatalf("case %d is %s, want %s", i, g.Name, c.Name)
		}
		if g.Applies != c.Want.Applies || g.Text != c.Want.Text || g.Model != c.Want.Model ||
			g.Effort != c.Want.Effort || g.EffortParam != c.Want.EffortParam || !jsSameFast(g.Fast, c.Want.Fast) ||
			!jsSameCode(g.Code, c.Want.Code) {
			t.Errorf("%s:\n got %+v\nwant %+v", c.Name, g, c.Want)
		}
		if c.Want.Applies {
			if g.Choice == nil || g.Choice.Model != c.Want.Model || g.Choice.Effort != c.Want.Effort || !jsSameFast(g.Choice.Fast, c.Want.Fast) {
				t.Errorf("%s choice %+v", c.Name, g.Choice)
			}
		} else if g.Choice != nil {
			t.Errorf("%s choice %+v", c.Name, g.Choice)
		}
	}
}

type jsCase struct {
	Name        string    `json:"name"`
	Applies     bool      `json:"applies"`
	Text        string    `json:"text"`
	Model       string    `json:"model"`
	Effort      string    `json:"effort"`
	EffortParam string    `json:"effort_param"`
	Fast        *bool     `json:"fast"`
	Code        *jsCode   `json:"code"`
	Choice      *jsChoice `json:"choice"`
}

type jsWant struct {
	Applies     bool    `json:"applies"`
	Text        string  `json:"text"`
	Model       string  `json:"model"`
	Effort      string  `json:"effort"`
	EffortParam string  `json:"effort_param"`
	Fast        *bool   `json:"fast"`
	Code        *jsCode `json:"code"`
}

type jsCode struct {
	Token   string `json:"token"`
	Family  string `json:"family"`
	Version string `json:"version"`
	Effort  string `json:"effort"`
	Fast    bool   `json:"fast"`
}

type jsChoice struct {
	Model  string `json:"model"`
	Effort string `json:"effort"`
	Fast   *bool  `json:"fast"`
}

func jsSameFast(got, want *bool) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}

func jsSameCode(got, want *jsCode) bool {
	if got == nil || want == nil {
		return got == nil && want == nil
	}
	return *got == *want
}
