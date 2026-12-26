package v3_32_24

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/modelchip"
)

const (
	extHostRel     = "molten/dist/electron-main/host.cjs"
	extRendererRel = "molten/dist/renderer/assets/startup-shared-fixture.js"
	extCodeNew     = "molten/dist/engine/tether-shortcode-fixture.cjs"
)

func writeAppFile(t *testing.T, app, rel, body string) {
	t.Helper()
	p := filepath.Join(app, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// markFeature appends mark to every existing file it names and writes a
// one-line script for its new file.
func markFeature(name, mark string, files []string, newRel string, bodies map[string]string) adapters.Feature {
	builds := map[string]string{}
	for _, rel := range files {
		builds[rel] = sumHex([]byte(bodies[rel]))
	}
	f := adapters.Feature{
		Name:   name,
		Files:  files,
		Builds: map[string]map[string]string{"3.32.24": builds},
		Transform: func(rel string, original []byte) ([]byte, error) {
			if rel == newRel {
				return []byte(name + "-script\n"), nil
			}
			return append(append([]byte{}, original...), []byte(mark)...), nil
		},
	}
	if newRel != "" {
		f.NewFiles = []adapters.NewFile{{Rel: newRel, Mode: 0o600}}
	}
	return f
}

func extBodies() map[string]string {
	return map[string]string{
		engineRel:      string(engineBody()),
		extHostRel:     "host-original\n",
		extRendererRel: "renderer-original\n",
	}
}

func extInstall(t *testing.T) (string, string, map[string]string) {
	t.Helper()
	app, backup := install(t)
	bodies := extBodies()
	for rel, body := range bodies {
		writeAppFile(t, app, rel, body)
	}
	return app, backup, bodies
}

// shortcodeFake names its engine file per version through FilesFor.
func shortcodeFake(bodies map[string]string) adapters.Feature {
	f := markFeature("molten-shortcode", "/*shortcode*/\n", nil, extCodeNew, bodies)
	f.Builds = map[string]map[string]string{"3.32.24": {engineRel: sumHex([]byte(bodies[engineRel]))}}
	f.FilesFor = func(version string) []string {
		if version == "3.32.24" {
			return []string{engineRel}
		}
		return nil
	}
	return f
}

func appExists(app, rel string) bool {
	_, err := os.Stat(filepath.Join(app, filepath.FromSlash(rel)))
	return err == nil
}

func TestExtensionOnlyShortcode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("features are not written on Windows")
	}
	app, backup, bodies := extInstall(t)
	in := New(app, backup)
	// The other points are in the catalog but not in the effective set.
	rep, err := rebuildFeature(t, in, []adapters.Feature{shortcodeFake(bodies)})
	if err != nil || !rep.Patched {
		t.Fatalf("rebuild: %v %+v", err, rep)
	}
	if len(rep.Features) != 1 || featureStatus(rep, "molten-shortcode") != adapters.FeatureApplied {
		t.Fatalf("states %+v", rep.Features)
	}
	engine := read(t, filepath.Join(app, filepath.FromSlash(engineRel)))
	if !strings.HasSuffix(engine, "/*shortcode*/\n") || strings.Contains(engine, "/*login*/") {
		t.Fatalf("engine %q", engine)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(extHostRel))); got != bodies[extHostRel] {
		t.Fatalf("host changed %q", got)
	}
	fi, err := os.Stat(filepath.Join(app, filepath.FromSlash(extCodeNew)))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("shortcode script %v %v", fi, err)
	}
	// A version FilesFor does not name is unsupported and changes nothing.
	off := shortcodeFake(bodies)
	off.FilesFor = func(string) []string { return nil }
	rep, err = rebuildFeature(t, in, []adapters.Feature{off})
	if err != nil || featureStatus(rep, "molten-shortcode") != adapters.FeatureUnsupported {
		t.Fatalf("no files for this version: %v %+v", err, rep.Features)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(engineRel))); got != bodies[engineRel] {
		t.Fatalf("engine not restored %q", got)
	}
	if appExists(app, extCodeNew) {
		t.Fatal("unsupported feature kept its script")
	}
}

func chipFake(bodies map[string]string) adapters.Feature {
	f := markFeature("molten-model-chip", "/*chip*/\n", nil, "", bodies)
	f.Builds = map[string]map[string]string{"3.32.24": {extRendererRel: sumHex([]byte(bodies[extRendererRel]))}}
	f.FilesFor = func(string) []string { return []string{extRendererRel} }
	f.Requires = []string{"molten-shortcode"}
	return f
}

func TestMoltenModelChipNeedsShortcode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("features are not written on Windows")
	}
	app, backup, bodies := extInstall(t)
	in := New(app, backup)
	rep, err := rebuildFeature(t, in, []adapters.Feature{chipFake(bodies)})
	if err != nil || !rep.Patched {
		t.Fatalf("rebuild: %v %+v", err, rep)
	}
	if got := featureStatus(rep, "molten-model-chip"); got != "needs-molten-shortcode" {
		t.Fatalf("status %q", got)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(extRendererRel))); got != bodies[extRendererRel] {
		t.Fatalf("renderer changed %q", got)
	}

	rep, err = rebuildFeature(t, in, []adapters.Feature{chipFake(bodies), shortcodeFake(bodies)})
	if err != nil || featureStatus(rep, "molten-model-chip") != adapters.FeatureApplied || featureStatus(rep, "molten-shortcode") != adapters.FeatureApplied {
		t.Fatalf("with shortcode: %v %+v", err, rep.Features)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(extRendererRel))); !strings.HasSuffix(got, "/*chip*/\n") {
		t.Fatalf("renderer %q", got)
	}

	// The registered point names no renderer file for the 3.32.24 fixture.
	real := modelchip.Feature()
	if real.Name != "molten-model-chip" || len(real.Requires) != 1 || real.Requires[0] != "molten-shortcode" || real.FilesFor == nil {
		t.Fatalf("modelchip %+v", real)
	}
	rep, err = rebuildFeature(t, in, []adapters.Feature{real})
	if err != nil || featureStatus(rep, "molten-model-chip") != "needs-molten-shortcode" {
		t.Fatalf("real alone: %v %+v", err, rep.Features)
	}
	rep, err = rebuildFeature(t, in, []adapters.Feature{real, shortcodeFake(bodies)})
	if err != nil || featureStatus(rep, "molten-model-chip") != adapters.FeatureUnsupported || featureStatus(rep, "molten-shortcode") != adapters.FeatureApplied {
		t.Fatalf("real with shortcode: %v %+v", err, rep.Features)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(extRendererRel))); got != bodies[extRendererRel] {
		t.Fatalf("renderer not restored %q", got)
	}
}

func TestPublicFeatureNamesAreTheCatalog(t *testing.T) {
	want := []string{"molten-login", "token-deliver", "molten-shortcode", "molten-model-chip"}
	got := adapters.PublicFeatureNames()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("names %v", got)
	}
	for _, n := range want {
		if !adapters.PublicFeature(n) {
			t.Fatalf("%s refused", n)
		}
	}
	for _, n := range []string{"extension", "", "Molten-Login", "fixture-feature"} {
		if adapters.PublicFeature(n) {
			t.Fatalf("%q accepted", n)
		}
	}
	a, ok := adapters.For("3.32.25")
	if !ok || a.Features == nil {
		t.Fatal("3.32.25 has no catalog")
	}
	seen := map[string]bool{}
	for _, f := range a.Features() {
		seen[f.Name] = true
	}
	if !seen["molten-login"] || !seen["token-deliver"] || !seen["molten-model-chip"] {
		t.Fatalf("catalog %v", seen)
	}
}
