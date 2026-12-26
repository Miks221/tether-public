package v3_32_24

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/shortcode"
)

const shortcodeArmed = `require("./tether-shortcode.cjs").wrap(r,e)`

func anchorSnippet(t *testing.T, feature string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("features", feature, "testdata", "engine-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// pinTo returns f with its 3.32.25 engine pin moved to body on the 3.32.24
// fixture install.
func pinTo(f adapters.Feature, body []byte) adapters.Feature {
	f.Builds = map[string]map[string]string{"3.32.24": {engineRel: sumHex(body)}}
	return f
}

func placeEngine(t *testing.T, body []byte) (string, *Installer) {
	t.Helper()
	app, backup := install(t)
	p := filepath.Join(app, filepath.FromSlash(engineRel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, body, 0o644); err != nil {
		t.Fatal(err)
	}
	return app, New(app, backup)
}

func TestMoltenChainOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("optional patches are not applied on Windows")
	}
	login := anchorSnippet(t, "moltenlogin")
	sk := anchorSnippet(t, "shortcode")
	body := append(append(append([]byte("/*engine*/\n"), login...), sk...), []byte("/*tail*/\n")...)
	loginKey := bytes.Repeat([]byte{0x11}, 32)
	features := func(order ...string) []adapters.Feature {
		var out []adapters.Feature
		for _, name := range order {
			switch name {
			case moltenlogin.Name:
				f := pinTo(moltenlogin.Feature(), body)
				f.Bind("ws://127.0.0.1:9/molten-login", loginKey)
				out = append(out, f)
			case shortcode.Name:
				out = append(out, pinTo(shortcode.Feature(), body))
			}
		}
		return out
	}

	var results [][]byte
	for _, order := range [][]string{{shortcode.Name, moltenlogin.Name}, {moltenlogin.Name, shortcode.Name}} {
		app, in := placeEngine(t, body)
		rep, err := rebuildFeature(t, in, features(order...))
		if err != nil || !rep.Patched {
			t.Fatalf("%v: %v %+v", order, err, rep)
		}
		for _, name := range []string{moltenlogin.Name, shortcode.Name} {
			if st := featureStatus(rep, name); st != adapters.FeatureApplied {
				t.Fatalf("%v: %s is %q", order, name, st)
			}
		}
		got := []byte(read(t, filepath.Join(app, filepath.FromSlash(engineRel))))
		for needle, want := range map[string]int{
			shortcode.Anchor: 1,
			shortcodeArmed:   1,
			`browserSignInListeners=(require("./tether-molten-login.cjs").attach(this),new Set);`: 1,
			`require("./tether-molten-login.cjs").opening(t,n)`:                                   1,
			`;try{require("./tether-molten-login.cjs")}catch{}`:                                   1,
			"browserSignInListeners=new Set;":                                                     0,
		} {
			if n := bytes.Count(got, []byte(needle)); n != want {
				t.Errorf("%v: %q appears %d times, want %d", order, needle, n, want)
			}
		}
		for _, rel := range []string{shortcode.ScriptRel, moltenlogin.ScriptRel} {
			fi, err := os.Stat(filepath.Join(app, filepath.FromSlash(rel)))
			if err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%v: %s %v %v", order, rel, err, fi)
			}
		}
		results = append(results, got)
	}
	if !bytes.Equal(results[0], results[1]) {
		t.Fatal("the engine depends on the order features are passed in")
	}
	f := features(moltenlogin.Name)[0]
	viaLogin, err := f.Transform(engineRel, body)
	if err != nil {
		t.Fatal(err)
	}
	s := shortcode.Feature()
	want, err := s.Transform(engineRel, viaLogin)
	if err != nil || !bytes.Equal(results[0], want) {
		t.Fatalf("chain is not login then shortcode: %v", err)
	}

	t.Run("anchor-missing", func(t *testing.T) {
		bare := append(append([]byte("/*engine*/\n"), login...), []byte("function sk(r,t){}\n")...)
		app, in := placeEngine(t, bare)
		rep, err := rebuildFeature(t, in, []adapters.Feature{pinTo(shortcode.Feature(), bare)})
		if err != nil || !rep.Patched {
			t.Fatalf("bridge still rebuilds: %v %+v", err, rep)
		}
		if st := featureStatus(rep, shortcode.Name); st != adapters.FeatureUnsupported {
			t.Fatalf("status %q", st)
		}
		if read(t, filepath.Join(app, filepath.FromSlash(engineRel))) != string(bare) {
			t.Fatal("engine changed")
		}
		if _, err := os.Stat(filepath.Join(app, filepath.FromSlash(shortcode.ScriptRel))); !os.IsNotExist(err) {
			t.Fatalf("script written: %v", err)
		}

		app, in = placeEngine(t, bare)
		lf := pinTo(moltenlogin.Feature(), bare)
		lf.Bind("ws://127.0.0.1:9/molten-login", loginKey)
		rep, err = rebuildFeature(t, in, []adapters.Feature{lf, pinTo(shortcode.Feature(), bare)})
		if err != nil || featureStatus(rep, moltenlogin.Name) != adapters.FeatureApplied || featureStatus(rep, shortcode.Name) != adapters.FeatureUnsupported {
			t.Fatalf("with login: %v %+v", err, rep.Features)
		}
		loginOnly, err := lf.Transform(engineRel, bare)
		if err != nil {
			t.Fatal(err)
		}
		if read(t, filepath.Join(app, filepath.FromSlash(engineRel))) != string(loginOnly) {
			t.Fatal("shortcode touched the engine without its anchor")
		}
	})
}
