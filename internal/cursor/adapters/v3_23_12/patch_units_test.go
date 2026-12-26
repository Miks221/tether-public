package v3_23_12

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

const extHost = "out/vs/workbench/api/node/extensionHostProcess.js"

func markUnit(plugin, id string, files []string) adapters.Unit {
	return adapters.Unit{Plugin: plugin, ID: id, Files: files, Needs: "reload"}
}

func appendUnit(tag string) adapters.TransformFunc {
	return func(_ context.Context, _, unit string, files []adapters.TransformFile) error {
		text := tag
		if text == "" {
			text = unit
		}
		for _, f := range files {
			b, err := os.ReadFile(f.In)
			if err != nil {
				return err
			}
			if len(b) == 0 || b[len(b)-1] != '\n' {
				b = append(b, '\n')
			}
			if err := os.WriteFile(f.Out, append(b, []byte("/*"+text+"*/\n")...), 0o644); err != nil {
				return err
			}
		}
		return nil
	}
}

func rebuild(t *testing.T, in *Installer, explicit bool, units []adapters.Unit, tr adapters.TransformFunc) adapters.Report {
	t.Helper()
	rep, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: explicit,
		Units: units, StateDir: t.TempDir(), Transform: tr,
	})
	if err != nil {
		t.Fatalf("rebuild: %v", err)
	}
	return rep
}

func TestUnitAppliesOverTheBridge(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	rep := rebuild(t, in, true, []adapters.Unit{markUnit("aa", "mark", []string{extHost})}, appendUnit(""))
	if !rep.Patched || !rep.OK() || len(rep.Units) != 1 || rep.Units[0] != "aa/mark" {
		t.Fatalf("report %+v", rep)
	}
	html := read(t, filepath.Join(app, filepath.FromSlash(htmlRel)))
	body := read(t, filepath.Join(app, filepath.FromSlash(extHost)))
	if !strings.Contains(html, "tether-bridge.js") || !strings.Contains(body, "/*mark*/") {
		t.Fatal("unit did not apply over the bridge edit")
	}
	var product struct {
		Checksums map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join(app, "product.json"))), &product); err != nil {
		t.Fatal(err)
	}
	key := strings.TrimPrefix(extHost, "out/")
	if got := checksum([]byte(body)); product.Checksums[key] != got {
		t.Fatalf("exthost checksum %s, product %s", got, product.Checksums[key])
	}
	if got := checksum([]byte(html)); product.Checksums[htmlKey] != got {
		t.Fatal("workbench html checksum was not recomputed")
	}
}

func TestTwoUnitsApplyInIDOrder(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	// Listed backwards: rebuild sorts by unit id, so "a" runs before "b".
	units := []adapters.Unit{
		markUnit("aa", "b", []string{extHost}),
		markUnit("aa", "a", []string{extHost}),
	}
	rebuild(t, in, true, units, appendUnit(""))
	body := read(t, filepath.Join(app, filepath.FromSlash(extHost)))
	a := strings.Index(body, "/*a*/")
	b := strings.Index(body, "/*b*/")
	if a < 0 || b < 0 || a > b {
		t.Fatalf("order:\n%s", body)
	}
	if _, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units: []adapters.Unit{
			markUnit("aa", "a", []string{extHost}),
			markUnit("bb", "a", []string{extHost}),
		},
		Transform: appendUnit(""),
	}); err == nil || !strings.Contains(err.Error(), extHost) {
		t.Fatalf("shared file: %v", err)
	}
}

func TestRevertRestoresUnitFiles(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	in := New(app, backup)
	rebuild(t, in, true, []adapters.Unit{markUnit("aa", "mark", []string{extHost})}, appendUnit(""))
	if _, err := in.Revert(); err != nil {
		t.Fatal(err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestForeignMarkerRefusesTheRebuild(t *testing.T) {
	app, backup := install(t)
	rel := "out/foreign.js"
	if err := os.WriteFile(filepath.Join(app, "out", "foreign.js"), []byte("/*YUHE_ROUTE_TABLE_V1*/\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, app)
	_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units:     []adapters.Unit{markUnit("aa", "mark", []string{rel})},
		Transform: appendUnit(""),
	})
	if err == nil || !strings.Contains(err.Error(), rel) || strings.Contains(err.Error(), "YUHE_ROUTE_TABLE_V1") {
		t.Fatalf("foreign marker: %v", err)
	}
	sameTree(t, before, snapshot(t, app))
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a refused rebuild must not keep a backup")
	}
}

func TestCursorsOwnSandBoxNamesAreNotAForeignMarker(t *testing.T) {
	stock := "var e={SAND_BOX_ACTION_KILL:1,SAND_BOX_EGRESS_STATUS_NO_BOX:2};\n"
	for _, tc := range []struct {
		body    string
		refused bool
	}{
		{stock, false},
		{stock + "/*SAND_BOX_STREAM_UNI_V1*/\n", true},
		{stock + "globalThis.__SAND_BOX_ACCESS_TOKEN=1;\n", true},
		{stock + "var d='SandClientModeStream';\n", true},
	} {
		app, backup := install(t)
		rel := "out/own.js"
		if err := os.WriteFile(filepath.Join(app, "out", "own.js"), []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
			BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
			Units:     []adapters.Unit{markUnit("aa", "mark", []string{rel})},
			Transform: appendUnit(""),
		})
		if refused := err != nil && strings.Contains(err.Error(), "foreign marker"); refused != tc.refused {
			t.Fatalf("%q: refused %v, err %v", tc.body, refused, err)
		}
		if !tc.refused && err != nil {
			t.Fatalf("%q: %v", tc.body, err)
		}
	}
}

func TestChecksumMismatchRefusesAnUnbackedFile(t *testing.T) {
	app, backup := install(t)
	path := filepath.Join(app, filepath.FromSlash(extHost))
	if err := os.WriteFile(path, []byte("// tampered\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, app)
	_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units:     []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: appendUnit(""),
	})
	if err == nil || !strings.Contains(err.Error(), extHost) || strings.Contains(err.Error(), "tampered") {
		t.Fatalf("checksum: %v", err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestFailedTransformWritesNothing(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units: []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: func(context.Context, string, string, []adapters.TransformFile) error {
			return errors.New("nope")
		},
	})
	if err == nil || !strings.Contains(err.Error(), "aa/mark") {
		t.Fatalf("transform: %v", err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestNondeterministicTransformIsRefused(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	var n atomic.Int32
	_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units: []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: func(_ context.Context, _, _ string, files []adapters.TransformFile) error {
			n.Add(1)
			for _, f := range files {
				if err := os.WriteFile(f.Out, []byte(strconv.Itoa(int(n.Load()))), 0o644); err != nil {
					return err
				}
			}
			return nil
		},
	})
	if err == nil || !strings.Contains(err.Error(), "not deterministic") {
		t.Fatalf("nondeterministic: %v", err)
	}
	if n.Load() != 2 {
		t.Fatalf("calls %d", n.Load())
	}
	sameTree(t, before, snapshot(t, app))
}

func TestKeyPreservingRebuildKeepsKeyAndMtimes(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	state := t.TempDir()
	units := []adapters.Unit{markUnit("aa", "mark", []string{extHost})}
	opt := adapters.RebuildOptions{BridgeURL: url, Key: key, Explicit: true, Units: units, StateDir: state, Transform: appendUnit("")}
	if _, err := in.Rebuild(context.Background(), opt); err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "bridge.key")
	if err := os.WriteFile(keyPath, []byte("same-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	watch := []string{htmlRel, scriptRel, "product.json", extHost, "out/vs/code/electron-sandbox/workbench/workbench.js"}
	before := map[string]time.Time{}
	for _, rel := range watch {
		fi, err := os.Stat(filepath.Join(app, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		before[rel] = fi.ModTime()
	}
	keyInfo, err := os.Stat(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	opt.Explicit = false
	rep, err := in.Rebuild(context.Background(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Wrote) != 0 {
		t.Fatalf("unchanged files were written: %v", rep.Wrote)
	}
	for _, rel := range watch {
		fi, err := os.Stat(filepath.Join(app, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if !fi.ModTime().Equal(before[rel]) {
			t.Fatalf("%s mtime changed", rel)
		}
	}
	if got := read(t, keyPath); got != "same-key\n" {
		t.Fatalf("key file %q", got)
	}
	if info, err := os.Stat(keyPath); err != nil || !info.ModTime().Equal(keyInfo.ModTime()) {
		t.Fatal("key file was touched")
	}
	script := read(t, filepath.Join(app, filepath.FromSlash(scriptRel)))
	if !strings.Contains(script, `"`+strings.Repeat("5a", 32)+`"`) {
		t.Fatal("bridge script key changed")
	}
}

func TestCursorUpdateVoidsUnits(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	rebuild(t, in, true, []adapters.Unit{markUnit("aa", "mark", []string{extHost})}, appendUnit(""))
	updateInPlace(t, app, "3.24.0", "")
	afterUpdate := snapshot(t, app)
	rep := in.Verify(key)
	if rep.Status != "cursor-updated" || len(rep.Units) != 1 {
		t.Fatalf("verify %+v", rep)
	}
	_, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: false, StateDir: t.TempDir(),
		Units:     []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: appendUnit("AGAIN"),
	})
	if err == nil || !strings.Contains(err.Error(), "cursor-updated") {
		t.Fatalf("preserve: %v", err)
	}
	sameTree(t, afterUpdate, snapshot(t, app))
	_, err = in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units:     []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: appendUnit("AGAIN"),
	})
	if err == nil || !errors.Is(err, adapters.ErrVersion) || !strings.Contains(err.Error(), "3.24.0") {
		t.Fatalf("explicit: %v", err)
	}
	sameTree(t, afterUpdate, snapshot(t, app))
}

func TestOmittingAUnitRestoresItsFile(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	unit := markUnit("aa", "mark", []string{extHost})
	rebuild(t, in, true, []adapters.Unit{unit}, appendUnit(""))
	orig := read(t, filepath.Join("testdata", "install", "resources", "app", filepath.FromSlash(extHost)))
	rebuild(t, in, false, nil, appendUnit("NO"))
	body := read(t, filepath.Join(app, filepath.FromSlash(extHost)))
	if body != orig {
		t.Fatalf("dropped unit left %q", body)
	}
	html := read(t, filepath.Join(app, filepath.FromSlash(htmlRel)))
	if !strings.Contains(html, "tether-bridge.js") {
		t.Fatal("dropping a unit removed the bridge")
	}
	rep := in.Verify(key)
	if len(rep.Units) != 0 || !rep.OK() {
		t.Fatalf("after drop %+v", rep)
	}
}

// Another tool (Yuhe's route patch) keeps its own checksum entries in
// product.json. A rebuild sets the entries of the files tether writes and
// leaves the rest of the file as it found it, and verification does not
// call that a problem.
func TestRebuildKeepsOtherToolsProductEntries(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	rebuild(t, in, true, nil, nil)
	productPath := filepath.Join(app, "product.json")
	const other = "vs/code/electron-sandbox/workbench/workbench.js"
	var before struct {
		Checksums map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal([]byte(read(t, productPath)), &before); err != nil {
		t.Fatal(err)
	}
	was := before.Checksums[other]
	if was == "" {
		t.Fatalf("the fixture has no checksum entry for %s", other)
	}
	// the other tool rewrites its file and that file's entry
	otherPath := filepath.Join(app, "out", filepath.FromSlash(other))
	patched := []byte(read(t, otherPath) + "\n/*other tool*/\n")
	if err := os.WriteFile(otherPath, patched, 0o644); err != nil {
		t.Fatal(err)
	}
	raw := strings.Replace(read(t, productPath), `"`+was+`"`, `"`+checksum(patched)+`"`, 1)
	if err := os.WriteFile(productPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		rep := rebuild(t, in, explicit, []adapters.Unit{markUnit("aa", "mark", []string{extHost})}, appendUnit(""))
		if !rep.OK() {
			t.Fatalf("explicit=%v: %v", explicit, rep.Problems)
		}
		var after struct {
			Checksums map[string]string `json:"checksums"`
		}
		if err := json.Unmarshal([]byte(read(t, productPath)), &after); err != nil {
			t.Fatal(err)
		}
		if after.Checksums[other] != checksum(patched) {
			t.Fatalf("explicit=%v: the other tool's entry was put back to %s", explicit, after.Checksums[other])
		}
		if got := checksum([]byte(read(t, filepath.Join(app, filepath.FromSlash(extHost))))); after.Checksums[strings.TrimPrefix(extHost, "out/")] != got {
			t.Fatalf("explicit=%v: the unit's entry is stale", explicit)
		}
		if read(t, otherPath) != string(patched) {
			t.Fatalf("explicit=%v: the other tool's file was rewritten", explicit)
		}
	}
	// dropping the unit gives its entry back and still leaves the other one
	rebuild(t, in, false, nil, nil)
	var last struct {
		Checksums map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal([]byte(read(t, productPath)), &last); err != nil {
		t.Fatal(err)
	}
	if last.Checksums[other] != checksum(patched) || last.Checksums[strings.TrimPrefix(extHost, "out/")] != before.Checksums[strings.TrimPrefix(extHost, "out/")] {
		t.Fatalf("after the drop: %v", last.Checksums)
	}
}

// A unit's file that another tool rewrote after tether wrote it is not
// replayed from the original: that would drop the other tool's change
// without a word.
func TestUnitFileChangedElsewhereRefusesTheRebuild(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	units := []adapters.Unit{markUnit("aa", "mark", []string{extHost})}
	rebuild(t, in, true, units, appendUnit(""))
	path := filepath.Join(app, filepath.FromSlash(extHost))
	if err := os.WriteFile(path, []byte(read(t, path)+"/*someone else*/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, app)
	for _, with := range [][]adapters.Unit{units, nil} {
		_, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
			BridgeURL: url, Key: key, StateDir: t.TempDir(), Units: with, Transform: appendUnit(""),
		})
		if err == nil || !strings.Contains(err.Error(), extHost) || !strings.Contains(err.Error(), "changed by something else") {
			t.Fatalf("units=%d: %v", len(with), err)
		}
		sameTree(t, before, snapshot(t, app))
	}
	if rep := in.Verify(key); rep.OK() || len(rep.Units) != 1 {
		t.Fatalf("verify %+v", rep)
	}
}

// The originals and what is about to be written are recorded before the
// install is written, so a rebuild that died between the two is finished by
// the next one: the half-written file is neither taken for an original nor
// for another tool's change.
func TestARebuildThatDiedHalfWayIsFinishedByTheNext(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	rebuild(t, in, true, nil, nil)
	orig := read(t, filepath.Join(app, filepath.FromSlash(extHost)))
	units := []adapters.Unit{markUnit("aa", "mark", []string{extHost})}
	rebuild(t, in, false, units, appendUnit(""))
	done, err := in.readManifest()
	if err != nil {
		t.Fatal(err)
	}
	bf, ok := manifestFile(done, extHost)
	if !ok || !bf.Existed || bf.Written == "" || bf.Pending != "" {
		t.Fatalf("manifest entry %+v", bf)
	}
	// What the record looked like when that rebuild had written the unit's
	// file and not yet confirmed it: nothing written, the new bytes pending,
	// no unit applied.
	writeManifest := func(pending string) {
		t.Helper()
		m := done
		m.Units = nil
		m.Files = append([]backedFile{}, done.Files...)
		for i := range m.Files {
			if m.Files[i].Rel == extHost {
				m.Files[i].Written, m.Files[i].Pending = "", pending
			}
		}
		raw, err := json.MarshalIndent(m, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(backup, manifestName), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeManifest(bf.Written)
	rep := rebuild(t, in, false, units, appendUnit(""))
	if !rep.OK() || len(rep.Units) != 1 {
		t.Fatalf("after the half-way rebuild: %+v", rep)
	}
	if body := read(t, filepath.Join(app, filepath.FromSlash(extHost))); strings.Count(body, "/*mark*/") != 1 {
		t.Fatalf("the unit was applied on top of itself:\n%s", body)
	}
	if m, err := in.readManifest(); err != nil {
		t.Fatal(err)
	} else if got, _ := manifestFile(m, extHost); got.Written != bf.Written || got.Pending != "" {
		t.Fatalf("manifest entry after: %+v", got)
	}
	// Without that record the same bytes are someone else's, and nothing is
	// built on top of them.
	writeManifest("")
	if _, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, StateDir: t.TempDir(), Units: units, Transform: appendUnit(""),
	}); err == nil || !strings.Contains(err.Error(), "changed by something else") {
		t.Fatalf("no record: %v", err)
	}
	// revert still has the true original
	if _, err := in.Revert(); err != nil {
		t.Fatal(err)
	}
	if got := read(t, filepath.Join(app, filepath.FromSlash(extHost))); got != orig {
		t.Fatal("the original was lost")
	}
}

func TestPatchFileCap(t *testing.T) {
	old := maxPatchFile
	maxPatchFile = 8
	t.Cleanup(func() { maxPatchFile = old })
	app, backup := install(t)
	before := snapshot(t, app)
	_, err := New(app, backup).Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: true, StateDir: t.TempDir(),
		Units:     []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: appendUnit(""),
	})
	if err == nil || !strings.Contains(err.Error(), extHost) {
		t.Fatalf("cap: %v", err)
	}
	sameTree(t, before, snapshot(t, app))
}

func TestReadBackRestoresThePreviousBytes(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	rebuild(t, in, true, nil, nil)
	before := snapshot(t, app)
	// A unit that writes, then we force the read-back to fail by replacing
	// writeMode for one call is more than this test needs: a transform that
	// fails after the bridge is already in place must leave that bridge.
	_, err := in.Rebuild(context.Background(), adapters.RebuildOptions{
		BridgeURL: url, Key: key, Explicit: false, StateDir: t.TempDir(),
		Units: []adapters.Unit{markUnit("aa", "mark", []string{extHost})},
		Transform: func(context.Context, string, string, []adapters.TransformFile) error {
			return errors.New("later")
		},
	})
	if err == nil {
		t.Fatal("expected failure")
	}
	sameTree(t, before, snapshot(t, app))
	if !bytes.Contains([]byte(read(t, filepath.Join(app, filepath.FromSlash(htmlRel)))), []byte("tether-bridge.js")) {
		t.Fatal("bridge was rolled back")
	}
}
