package v3_32_24

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/modelchip"
)

// chipBody is a renderer stand-in built from the 3.32.25 anchor fragment.
func chipBody(t *testing.T) []byte {
	t.Helper()
	frag, err := os.ReadFile(filepath.Join("features", "modelchip", "testdata", "renderer-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte("!function(){}();\nimport{a as e}from\"./rolldown-runtime.js\";\n"), frag...)
}

// chipOn moves the real point's 3.32.25 renderer pin to body on the 3.32.24
// fixture install.
func chipOn(body []byte) adapters.Feature {
	f := modelchip.Feature()
	f.FilesFor = func(version string) []string {
		if version == "3.32.24" {
			return []string{modelchip.RendererRel}
		}
		return nil
	}
	f.Builds = map[string]map[string]string{"3.32.24": {modelchip.RendererRel: sumHex(body)}}
	return f
}

func TestMoltenModelChipUnsupported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("features are not written on Windows")
	}
	body := chipBody(t)
	missing := bytes.Replace(body, []byte("function eVn(e){"), []byte("function eVn(r){"), 1)
	twice := append(append([]byte{}, body...), []byte("function $Bn(e){}\n")...)
	wrongHash := chipOn(body)
	wrongHash.Builds["3.32.24"][modelchip.RendererRel] = strings.Repeat("ab", 32)
	cases := []struct {
		name string
		body []byte
		chip adapters.Feature
		want string
	}{
		{"version-not-listed", body, modelchip.Feature(), adapters.FeatureUnsupported},
		{"hash-mismatch", body, wrongHash, adapters.FeatureUnsupported},
		{"anchor-missing", missing, chipOn(missing), adapters.FeatureUnsupported},
		{"anchor-repeated", twice, chipOn(twice), adapters.FeatureFailed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			app, backup, bodies := extInstall(t)
			writeAppFile(t, app, modelchip.RendererRel, string(c.body))
			in := New(app, backup)
			rep, err := rebuildFeature(t, in, []adapters.Feature{c.chip, shortcodeFake(bodies)})
			if err != nil || !rep.Patched {
				t.Fatalf("rebuild: %v %+v", err, rep)
			}
			if st := featureStatus(rep, modelchip.Name); st != c.want {
				t.Fatalf("model chip %q, want %q", st, c.want)
			}
			if st := featureStatus(rep, "molten-shortcode"); st != adapters.FeatureApplied {
				t.Fatalf("shortcode %q", st)
			}
			if got := read(t, filepath.Join(app, filepath.FromSlash(modelchip.RendererRel))); got != string(c.body) {
				t.Fatal("renderer changed")
			}
			if got := read(t, filepath.Join(app, filepath.FromSlash(engineRel))); !strings.HasSuffix(got, "/*shortcode*/\n") {
				t.Fatalf("engine %q", got)
			}
		})
	}

	t.Run("applied", func(t *testing.T) {
		app, backup, bodies := extInstall(t)
		writeAppFile(t, app, modelchip.RendererRel, string(body))
		in := New(app, backup)
		rep, err := rebuildFeature(t, in, []adapters.Feature{chipOn(body), shortcodeFake(bodies)})
		if err != nil || featureStatus(rep, modelchip.Name) != adapters.FeatureApplied || featureStatus(rep, "molten-shortcode") != adapters.FeatureApplied {
			t.Fatalf("rebuild: %v %+v", err, rep.Features)
		}
		got := []byte(read(t, filepath.Join(app, filepath.FromSlash(modelchip.RendererRel))))
		if !bytes.HasPrefix(got, []byte("var __tetherShortcode=")) || bytes.Count(got, []byte(modelchip.Call)) != 3 {
			t.Fatalf("renderer:\n%.300s", got)
		}
		// Turning the point off puts the original bundle back.
		rep, err = rebuildFeature(t, in, []adapters.Feature{shortcodeFake(bodies)})
		if err != nil || featureStatus(rep, "molten-shortcode") != adapters.FeatureApplied {
			t.Fatalf("off: %v %+v", err, rep.Features)
		}
		if read(t, filepath.Join(app, filepath.FromSlash(modelchip.RendererRel))) != string(body) {
			t.Fatal("renderer not restored")
		}
	})
}
