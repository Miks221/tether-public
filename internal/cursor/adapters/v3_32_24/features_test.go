package v3_32_24

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/moltenlogin"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/tokendeliver"
)

const (
	engineRel   = "molten/dist/engine/engine.cjs"
	fixtureRel  = "molten/dist/engine/tether-fixture.cjs"
	fixtureMark = "/*fixture*/\n"
	anchorText  = "ANCHOR-ONCE"
)

func engineBody() []byte {
	return []byte("engine-original-v1\n" + anchorText + "\n")
}

func sumHex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func writeEngine(t *testing.T, app string) {
	t.Helper()
	p := filepath.Join(app, filepath.FromSlash(engineRel))
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, engineBody(), 0o644); err != nil {
		t.Fatal(err)
	}
}

func fakeFeature(anchor func(string, []byte) int) adapters.Feature {
	return adapters.Feature{
		Name:  "fixture-feature",
		Files: []string{engineRel},
		NewFiles: []adapters.NewFile{{
			Rel: fixtureRel, Mode: 0o600,
		}},
		Builds: map[string]map[string]string{
			"3.32.24": {engineRel: sumHex(engineBody())},
		},
		Anchor: anchor,
		Transform: func(rel string, original []byte) ([]byte, error) {
			if rel == fixtureRel {
				return []byte("fixture-script\n"), nil
			}
			return append(append([]byte{}, original...), []byte(fixtureMark)...), nil
		},
	}
}

func onceAnchor(rel string, original []byte) int {
	return bytes.Count(original, []byte(anchorText))
}

func rebuildFeature(t *testing.T, in *Installer, feats []adapters.Feature) (adapters.Report, error) {
	t.Helper()
	return in.Rebuild(t.Context(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true,
		StateDir: t.TempDir(), Features: feats,
	})
}

func featureStatus(rep adapters.Report, name string) string {
	for _, st := range rep.Features {
		if st.Name == name {
			return st.Status
		}
	}
	return ""
}

func TestFeatureUnsupportedBuild(t *testing.T) {
	app, backup := install(t)
	writeEngine(t, app)
	before := read(t, filepath.Join(app, filepath.FromSlash(engineRel)))
	f := fakeFeature(onceAnchor)
	f.Builds["3.32.24"][engineRel] = strings.Repeat("ab", 32)
	in := New(app, backup)
	rep, err := rebuildFeature(t, in, []adapters.Feature{f})
	if err != nil || !rep.Patched {
		t.Fatalf("bridge still rebuilds: %v %+v", err, rep)
	}
	if featureStatus(rep, "fixture-feature") != adapters.FeatureUnsupported {
		t.Fatalf("status %q", featureStatus(rep, "fixture-feature"))
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(engineRel))); got != before {
		t.Fatalf("engine changed:\n%s", got)
	}
}

func TestFeatureAnchorNotUnique(t *testing.T) {
	app, backup := install(t)
	writeEngine(t, app)
	before := read(t, filepath.Join(app, filepath.FromSlash(engineRel)))
	f := fakeFeature(func(string, []byte) int { return 2 })
	in := New(app, backup)
	rep, err := rebuildFeature(t, in, []adapters.Feature{f})
	if err != nil || !rep.Patched {
		t.Fatalf("bridge still rebuilds: %v %+v", err, rep)
	}
	if featureStatus(rep, "fixture-feature") != adapters.FeatureFailed {
		t.Fatalf("status %q", featureStatus(rep, "fixture-feature"))
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(engineRel))); got != before {
		t.Fatal("engine changed")
	}
}

func TestFeatureOffRestoresBytes(t *testing.T) {
	app, backup := install(t)
	writeEngine(t, app)
	original := engineBody()
	in := New(app, backup)
	if _, err := rebuildFeature(t, in, []adapters.Feature{fakeFeature(onceAnchor)}); err != nil {
		t.Fatal(err)
	}
	got := read(t, filepath.Join(app, filepath.FromSlash(engineRel)))
	if !strings.Contains(got, fixtureMark) {
		t.Fatal("feature did not apply")
	}
	if _, err := os.Stat(filepath.Join(app, filepath.FromSlash(fixtureRel))); err != nil {
		t.Fatal(err)
	}
	if _, err := rebuildFeature(t, in, nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal([]byte(read(t, filepath.Join(app, filepath.FromSlash(engineRel)))), original) {
		t.Fatal("engine was not restored")
	}
	if _, err := os.Stat(filepath.Join(app, filepath.FromSlash(fixtureRel))); !os.IsNotExist(err) {
		t.Fatalf("new script still present: %v", err)
	}
}

func TestFeatureTransformDeterministic(t *testing.T) {
	app, backup := install(t)
	writeEngine(t, app)
	before := snapshot(t, app)
	f := fakeFeature(onceAnchor)
	var n atomic.Int32
	f.Transform = func(rel string, original []byte) ([]byte, error) {
		n.Add(1)
		return append(append([]byte{}, original...), byte(n.Load())), nil
	}
	in := New(app, backup)
	_, err := rebuildFeature(t, in, []adapters.Feature{f})
	if err == nil || !strings.Contains(err.Error(), "not deterministic") {
		t.Fatalf("err %v", err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestFeatureRebuildRollback(t *testing.T) {
	app, backup := install(t)
	writeEngine(t, app)
	before := snapshot(t, app)
	in := New(app, backup)
	in.faultRel = fixtureRel
	_, err := rebuildFeature(t, in, []adapters.Feature{fakeFeature(onceAnchor)})
	if err == nil || !strings.Contains(err.Error(), "fault") {
		t.Fatalf("err %v", err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestFeatureFilesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("mode bits")
	}
	t.Run("kept", func(t *testing.T) {
		app, backup := install(t)
		writeEngine(t, app)
		in := New(app, backup)
		if _, err := rebuildFeature(t, in, []adapters.Feature{fakeFeature(onceAnchor)}); err != nil {
			t.Fatal(err)
		}
		fi, err := os.Stat(filepath.Join(app, filepath.FromSlash(fixtureRel)))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %04o", fi.Mode().Perm())
		}
		parent, err := os.Stat(filepath.Dir(filepath.Join(app, filepath.FromSlash(fixtureRel))))
		if err != nil {
			t.Fatal(err)
		}
		if parent.Mode().Perm()&0o077 != 0 {
			t.Fatalf("parent mode %04o", parent.Mode().Perm())
		}
	})
	t.Run("parent", func(t *testing.T) {
		app, backup := install(t)
		writeEngine(t, app)
		before := snapshot(t, app)
		in := New(app, backup)
		in.afterNewFile = func(rel, abs string) {
			if rel != fixtureRel {
				return
			}
			if err := os.Chmod(filepath.Dir(abs), 0o757); err != nil {
				t.Error(err)
			}
		}
		_, err := rebuildFeature(t, in, []adapters.Feature{fakeFeature(onceAnchor)})
		if err == nil || !strings.Contains(err.Error(), "wider") {
			t.Fatalf("err %v", err)
		}
		sameTree(t, before, snapshot(t, app))
		parent, err := os.Stat(filepath.Dir(filepath.Join(app, filepath.FromSlash(fixtureRel))))
		if err != nil {
			t.Fatal(err)
		}
		if parent.Mode().Perm() != 0o700 {
			t.Fatalf("parent mode %04o", parent.Mode().Perm())
		}
	})
}

func TestFeatureWindowsUnregistered(t *testing.T) {
	a, ok := adapters.For("3.32.24")
	if !ok || a.Features == nil {
		t.Fatal("production catalog missing")
	}
	found := false
	for _, f := range a.Features() {
		if f.Name == "molten-login" {
			found = true
		}
	}
	if !found {
		t.Fatal("production catalog has no molten-login")
	}
	app, backup := install(t)
	writeEngine(t, app)
	before := read(t, filepath.Join(app, filepath.FromSlash(engineRel)))
	in := New(app, backup)
	apply, states := in.PreviewFeatures("3.32.24", "windows", []adapters.Feature{fakeFeature(onceAnchor)})
	if len(apply) != 0 || len(states) != 1 || states[0].Status != adapters.FeatureUnsupported {
		t.Fatalf("preview %+v %+v", apply, states)
	}
	rep, err := in.Rebuild(t.Context(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Features: []adapters.Feature{fakeFeature(onceAnchor)}, FeatureOS: "windows",
	})
	if err != nil || !rep.Patched {
		t.Fatalf("bridge: %v %+v", err, rep)
	}
	if featureStatus(rep, "fixture-feature") != adapters.FeatureUnsupported {
		t.Fatalf("status %q", featureStatus(rep, "fixture-feature"))
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(engineRel))); got != before {
		t.Fatal("windows rebuild changed the engine")
	}
}

func TestTokenDeliverWithoutMoltenLogin(t *testing.T) {
	login := moltenlogin.Feature()
	if len(login.Files) != 1 || login.Files[0] != moltenlogin.EngineRel {
		t.Fatalf("molten files %v", login.Files)
	}
	f := tokendeliver.Feature()
	if len(f.Files) != 1 || f.Files[0] != tokendeliver.HostRel || !f.MissUnsupported {
		t.Fatalf("files %+v miss %v", f.Files, f.MissUnsupported)
	}
	for _, rel := range f.Files {
		if rel == moltenlogin.EngineRel {
			t.Fatal("token-deliver names the engine")
		}
	}
	raw, err := os.ReadFile(filepath.Join("features", "tokendeliver", "testdata", "host-3.32.25.sha256"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Builds["3.32.25"][tokendeliver.HostRel] != strings.TrimSpace(string(raw)) {
		t.Fatal("host hash")
	}
	snippet, err := os.ReadFile(filepath.Join("features", "tokendeliver", "testdata", "host-anchors.js"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Anchor(tokendeliver.HostRel, snippet) != 1 || f.Anchor(tokendeliver.HostRel, append(snippet, snippet...)) != 2 {
		t.Fatal("anchor count")
	}
	key := bytes.Repeat([]byte{0x11}, 32)
	f.Bind("ws://127.0.0.1:9/molten-login", key)
	patched, err := f.Transform(tokendeliver.HostRel, snippet)
	if err != nil {
		t.Fatal(err)
	}
	needle := []byte(`let s=Tv(r,jh);if(s!==void 0){Cf?.store(s);return}`)
	if bytes.Count(patched, needle) != 1 || bytes.Count(patched, []byte("Cf?.store(s)")) != 1 {
		t.Fatal("handler line was rewritten")
	}
	if !bytes.Contains(patched, []byte(`require("./tether-token-deliver.cjs").attach(function(s)`)) || !bytes.Contains(patched, []byte(`throw new Error("no-store")`)) {
		t.Fatal("loader does not read Cf at call time")
	}
	if bytes.Contains(patched, []byte("overrideAccessToken")) {
		t.Fatal("weaker writer")
	}
	script, err := f.Transform(tokendeliver.ScriptRel, nil)
	if err != nil || bytes.Contains(script, []byte("__")) || !bytes.Contains(script, []byte(`role: "host"`)) && !bytes.Contains(script, []byte(`ROLE = "host"`)) {
		t.Fatalf("script %v", err)
	}
	off, err := render(adapters.ApplyOptions{BridgeURL: "ws://127.0.0.1:9/bridge", Key: key})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(off, []byte("const TOKEN_DELIVER = false;")) || !bytes.Contains(off, []byte(`const MOLTEN_LOGIN_KEY = "";`)) {
		t.Fatal("gate left on")
	}
	if bytes.Contains(off, key) {
		t.Fatal("molten key embedded while the gate is off")
	}
	on, err := render(adapters.ApplyOptions{
		BridgeURL: "ws://127.0.0.1:9/bridge", Key: key,
		TokenDeliver: true, MoltenLoginURL: "ws://127.0.0.1:9/molten-login", MoltenLoginKey: key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(on, []byte("const TOKEN_DELIVER = true;")) || !bytes.Contains(on, []byte(`role: "workbench"`)) || !bytes.Contains(on, []byte("session.deliver")) {
		t.Fatal("workbench deliver was not rendered")
	}
	prefix := []byte(LoginShape().EncryptedPrefix)
	if len(prefix) == 0 || !bytes.Contains(on, prefix) || !bytes.Contains(script, prefix) || !bytes.Contains(off, prefix) {
		t.Fatal("refuse prefix was not rendered from the login shape")
	}

	app, backup := install(t)
	hostBody := []byte("host-without-the-anchor\n")
	hostPath := filepath.Join(app, filepath.FromSlash(tokendeliver.HostRel))
	if err := os.MkdirAll(filepath.Dir(hostPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hostPath, hostBody, 0o644); err != nil {
		t.Fatal(err)
	}
	enginePath := filepath.Join(app, filepath.FromSlash(engineRel))
	engineBefore := []byte("engine-left-alone\n")
	if err := os.MkdirAll(filepath.Dir(enginePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(enginePath, engineBefore, 0o644); err != nil {
		t.Fatal(err)
	}
	in := New(app, backup)
	rep, err := in.Rebuild(t.Context(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Features: []adapters.Feature{f},
	})
	if err != nil || !rep.Patched {
		t.Fatalf("bridge: %v %+v", err, rep)
	}
	if featureStatus(rep, "token-deliver") != adapters.FeatureUnsupported {
		t.Fatalf("status %q", featureStatus(rep, "token-deliver"))
	}
	if read(t, hostPath) != string(hostBody) || read(t, enginePath) != string(engineBefore) {
		t.Fatal("token-deliver changed a file it does not own or a hash miss")
	}

	placeHost := func(body []byte) (string, *Installer) {
		t.Helper()
		app, backup := install(t)
		p := filepath.Join(app, filepath.FromSlash(tokendeliver.HostRel))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, body, 0o644); err != nil {
			t.Fatal(err)
		}
		return p, New(app, backup)
	}
	missBody := []byte("host-without-the-anchor\n")
	missPath, missIn := placeHost(missBody)
	miss := tokendeliver.Feature()
	miss.Builds = map[string]map[string]string{"3.32.24": {tokendeliver.HostRel: sumHex(missBody)}}
	rep, err = missIn.Rebuild(t.Context(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Features: []adapters.Feature{miss},
	})
	if err != nil || featureStatus(rep, "token-deliver") != adapters.FeatureUnsupported {
		t.Fatalf("missing anchor: %v %q", err, featureStatus(rep, "token-deliver"))
	}
	if read(t, missPath) != string(missBody) {
		t.Fatal("missing anchor rewrote host.cjs")
	}

	doubled := append(append([]byte{}, snippet...), snippet...)
	doublePath, doubleIn := placeHost(doubled)
	two := tokendeliver.Feature()
	two.Builds = map[string]map[string]string{"3.32.24": {tokendeliver.HostRel: sumHex(doubled)}}
	rep, err = doubleIn.Rebuild(t.Context(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Features: []adapters.Feature{two},
	})
	if err != nil || featureStatus(rep, "token-deliver") != adapters.FeatureFailed {
		t.Fatalf("two anchors: %v %q", err, featureStatus(rep, "token-deliver"))
	}
	if read(t, doublePath) != string(doubled) {
		t.Fatal("two anchors rewrote host.cjs")
	}
}
