package v3_32_24

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// install copies testdata/install into a temp dir and returns its
// resources/app directory and a backup dir next to it.
func install(t *testing.T) (app, backup string) {
	t.Helper()
	dst := t.TempDir()
	src := filepath.Join("testdata", "install")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, raw, 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dst, "resources", "app"), filepath.Join(t.TempDir(), "patch-backup")
}

func snapshot(t *testing.T, app string) map[string][32]byte {
	t.Helper()
	out := map[string][32]byte{}
	_ = filepath.WalkDir(app, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			raw, _ := os.ReadFile(p)
			rel, _ := filepath.Rel(app, p)
			out[filepath.ToSlash(rel)] = sha256.Sum256(raw)
		}
		return nil
	})
	return out
}

func read(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

var key = bytes.Repeat([]byte{0x5a}, 32)

const url = "ws://127.0.0.1:7421/bridge"

func apply(t *testing.T, in *Installer) adapters.Report {
	t.Helper()
	rep, err := in.Apply(adapters.ApplyOptions{BridgeURL: url, Key: key})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	return rep
}

func TestApplyWritesOnlyTheThreeFiles(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	in := New(app, backup)
	rep := apply(t, in)
	if !rep.Patched || !rep.OK() {
		t.Fatalf("report %+v", rep)
	}
	after := snapshot(t, app)
	changed := []string{}
	for rel, sum := range after {
		if before[rel] != sum {
			changed = append(changed, rel)
		}
	}
	for rel := range before {
		if _, ok := after[rel]; !ok {
			t.Fatalf("apply deleted %s", rel)
		}
	}
	got := strings.Join(sortStrings(changed), ",")
	want := "out/vs/code/electron-sandbox/workbench/tether-bridge.js,out/vs/code/electron-sandbox/workbench/workbench.html,product.json"
	if got != want {
		t.Fatalf("changed files: %s", got)
	}
	html := read(t, filepath.Join(app, filepath.FromSlash(workbenchDir), "workbench.html"))
	if strings.Count(html, "tether-bridge.js?v=") != 1 || !strings.Contains(html, `<script src="./workbench.js" type="module"></script>`) {
		t.Fatalf("script tag:\n%s", html)
	}
	if strings.Index(html, "workbench.js") > strings.Index(html, "tether-bridge.js") {
		t.Fatal("the bridge must load after workbench.js")
	}
	script := read(t, filepath.Join(app, filepath.FromSlash(workbenchDir), ScriptName))
	if !strings.Contains(script, `"`+url+`"`) || !strings.Contains(script, `"`+strings.Repeat("5a", 32)+`"`) || strings.Contains(script, "__TETHER_") {
		t.Fatal("bridge script placeholders not filled")
	}
	if !strings.Contains(script, "setCardLabels(msg.labels)") {
		t.Fatal("the script must take its card labels from the node's acknowledgement")
	}
	if vr := in.Verify(key); !vr.OK() || !vr.Patched {
		t.Fatalf("verify after apply: %+v", vr)
	}
}

func TestChecksumsAreRecomputedLikeVSCode(t *testing.T) {
	app, backup := install(t)
	apply(t, New(app, backup))
	var product struct {
		Checksums map[string]string `json:"checksums"`
	}
	if err := json.Unmarshal([]byte(read(t, filepath.Join(app, "product.json"))), &product); err != nil {
		t.Fatal(err)
	}
	for rel, want := range product.Checksums {
		if got := checksum([]byte(read(t, filepath.Join(app, "out", filepath.FromSlash(rel))))); got != want {
			t.Fatalf("%s: checksum %s, product.json %s", rel, got, want)
		}
	}
	orig := read(t, filepath.Join("testdata", "install", "resources", "app", "product.json"))
	now := read(t, filepath.Join(app, "product.json"))
	if len(strings.Split(orig, "\n")) != len(strings.Split(now, "\n")) || strings.Count(orig, "\t") != strings.Count(now, "\t") {
		t.Fatal("product.json formatting must be kept; only the html checksum value changes")
	}
}

func TestRevertRestoresByteForByteAndClearsBackup(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	in := New(app, backup)
	apply(t, in)
	apply(t, in) // a re-apply rotates the script but must keep the original backup
	rep, err := in.Revert()
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if rep.Patched {
		t.Fatalf("report after revert: %+v", rep)
	}
	after := snapshot(t, app)
	if len(after) != len(before) {
		t.Fatalf("file set differs after revert: %d vs %d", len(after), len(before))
	}
	for rel, sum := range before {
		if after[rel] != sum {
			t.Fatalf("%s differs from the original", rel)
		}
	}
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup dir must be gone: %v", err)
	}
	if _, err := in.Revert(); !errors.Is(err, adapters.ErrNotPatched) {
		t.Fatalf("second revert: %v", err)
	}
}

func TestVersionMismatchTouchesNothing(t *testing.T) {
	app, backup := install(t)
	pj := filepath.Join(app, "product.json")
	if err := os.WriteFile(pj, []byte(strings.Replace(read(t, pj), `"version": "3.32.24"`, `"version": "3.33.0"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, app)
	_, err := New(app, backup).Apply(adapters.ApplyOptions{BridgeURL: url, Key: key})
	if !errors.Is(err, adapters.ErrVersion) || !strings.Contains(err.Error(), "3.33.0") {
		t.Fatalf("want a version error naming 3.33.0, got %v", err)
	}
	after := snapshot(t, app)
	for rel, sum := range before {
		if after[rel] != sum {
			t.Fatalf("%s was touched", rel)
		}
	}
	if len(after) != len(before) {
		t.Fatal("files were added")
	}
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("no backup may be created on refusal")
	}
}

func TestChecksumSelfCheckGuardsTheWrite(t *testing.T) {
	app, backup := install(t)
	js := filepath.Join(app, filepath.FromSlash(workbenchDir), "workbench.js")
	if err := os.WriteFile(js, []byte("// changed outside tether\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before := snapshot(t, app)
	if _, err := New(app, backup).Apply(adapters.ApplyOptions{BridgeURL: url, Key: key}); !errors.Is(err, adapters.ErrInconsist) {
		t.Fatalf("want ErrInconsist, got %v", err)
	}
	after := snapshot(t, app)
	for rel, sum := range before {
		if after[rel] != sum {
			t.Fatalf("%s was touched", rel)
		}
	}
}

func TestReplacesTheOldContinueSendLine(t *testing.T) {
	app, backup := install(t)
	dir := filepath.Join(app, filepath.FromSlash(workbenchDir))
	html := filepath.Join(dir, "workbench.html")
	old := strings.Replace(read(t, html), `<script src="./workbench.js" type="module"></script>`,
		"<script src=\"./workbench.js\" type=\"module\"></script>\n\t<script src=\"./continue-send.js?v=4\" type=\"module\"></script>", 1)
	if err := os.WriteFile(html, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "continue-send.js"), []byte("// earlier local patch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	fixChecksum(t, app)
	original := read(t, html)
	in := New(app, backup)
	apply(t, in)
	patched := read(t, html)
	if strings.Contains(patched, "continue-send.js") || strings.Count(patched, "tether-bridge.js") != 1 {
		t.Fatalf("old line not replaced:\n%s", patched)
	}
	if read(t, filepath.Join(dir, "continue-send.js")) != "// earlier local patch\n" {
		t.Fatal("the earlier script file stays untouched")
	}
	if _, err := in.Revert(); err != nil {
		t.Fatal(err)
	}
	if read(t, html) != original {
		t.Fatal("revert must bring back the earlier line exactly")
	}
}

func TestVerifyFindsProblems(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	if rep := in.Verify(key); rep.Patched || rep.OK() {
		t.Fatalf("unpatched install: %+v", rep)
	}
	apply(t, in)
	if rep := in.Verify(bytes.Repeat([]byte{1}, 32)); rep.OK() {
		t.Fatal("a bridge key that differs from the script must be reported")
	}
	html := filepath.Join(app, filepath.FromSlash(workbenchDir), "workbench.html")
	if err := os.WriteFile(html, []byte(read(t, html)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := in.Verify(key)
	if rep.OK() || !strings.Contains(strings.Join(rep.Problems, ";"), "checksum") {
		t.Fatalf("checksum drift not reported: %+v", rep)
	}
}

func TestScriptIsWrittenForTheOwnerOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX mode bits; on Windows the install directory's ACL decides")
	}
	app, backup := install(t)
	in := New(app, backup)
	apply(t, in)
	p := filepath.Join(app, filepath.FromSlash(scriptRel))
	mode := func() os.FileMode {
		t.Helper()
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode().Perm()
	}
	if m := mode(); m != 0o600 {
		t.Fatalf("script mode %04o, want 0600", m)
	}
	if err := os.Chmod(p, 0o644); err != nil {
		t.Fatal(err)
	}
	if rep := in.Verify(key); rep.OK() || !strings.Contains(strings.Join(rep.Problems, ";"), "readable by other accounts") {
		t.Fatalf("a script others can read must be a problem: %+v", rep)
	}
	apply(t, in) // a re-apply writes it owner-only again
	if m := mode(); m != 0o600 {
		t.Fatalf("script mode after re-apply %04o", m)
	}
}

func TestExposedMode(t *testing.T) {
	for mode, want := range map[os.FileMode]bool{0o600: false, 0o400: false, 0o700: false, 0o640: true, 0o604: true, 0o644: true, 0o666: true} {
		if got := exposedMode(mode); got != want {
			t.Errorf("%04o: %v, want %v", mode, got, want)
		}
	}
}

func TestUnderProfile(t *testing.T) {
	const app = `C:\Users\me\AppData\Local\Programs\cursor\resources\app`
	for _, c := range []struct {
		app   string
		roots []string
		want  bool
	}{
		{app, []string{`C:\Users\me`}, true},
		{app, []string{"", `C:\Users\me\AppData\Local`}, true},
		{app, []string{`C:\Users\me\`}, true},
		{`c:/users/ME/appdata/local/programs/cursor/resources/app`, []string{`C:\Users\me`}, true},
		{`C:\Program Files\cursor\resources\app`, []string{`C:\Users\me`, `C:\Users\me\AppData\Local`}, false},
		{`C:\Users\me2\cursor\resources\app`, []string{`C:\Users\me`}, false},
		{`C:\Users\me\..\Public\cursor\resources\app`, []string{`C:\Users\me`}, false},
		{app, []string{"", ""}, false},
		{app, nil, false},
	} {
		if got := underProfile(c.app, c.roots...); got != c.want {
			t.Errorf("underProfile(%q, %q) = %v, want %v", c.app, c.roots, got, c.want)
		}
	}
}

func TestVerifyWarnsWhenCursorIsOutsideTheProfile(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows only; elsewhere the script's mode bits are checked")
	}
	app, backup := install(t)
	in := New(app, backup)
	t.Setenv("USERPROFILE", filepath.Dir(filepath.Dir(app)))
	t.Setenv("LOCALAPPDATA", "")
	if rep := apply(t, in); !rep.OK() || len(rep.Warnings) != 0 {
		t.Fatalf("an install inside the profile: %+v", rep)
	}
	elsewhere := t.TempDir()
	t.Setenv("USERPROFILE", elsewhere)
	t.Setenv("LOCALAPPDATA", elsewhere)
	rep := in.Verify(key)
	if !rep.OK() || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "other accounts") {
		t.Fatalf("an install outside the profile must warn without failing: %+v", rep)
	}
}

// updateInPlace makes the install look like Cursor updated itself to version
// after the patch was applied; a non-empty html also replaces workbench.html,
// as an update that ships its own copy does.
func updateInPlace(t *testing.T, app, version, html string) {
	t.Helper()
	pj := filepath.Join(app, "product.json")
	if err := os.WriteFile(pj, []byte(strings.Replace(read(t, pj), `"version": "`+Version+`"`, `"version": "`+version+`"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if html != "" {
		if err := os.WriteFile(filepath.Join(app, filepath.FromSlash(htmlRel)), []byte(html), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func sameTree(t *testing.T, before, after map[string][32]byte) {
	t.Helper()
	if len(after) != len(before) {
		t.Fatalf("file set changed: %d vs %d files", len(after), len(before))
	}
	for rel, sum := range before {
		if after[rel] != sum {
			t.Fatalf("%s was written", rel)
		}
	}
}

func TestRevertAfterAnUpdateThatReplacedThePatch(t *testing.T) {
	app, backup := install(t)
	original := read(t, filepath.Join(app, filepath.FromSlash(htmlRel)))
	in := New(app, backup)
	apply(t, in)
	updateInPlace(t, app, "3.33.0", original)
	before := snapshot(t, app)
	rep, err := in.Revert()
	if err != nil {
		t.Fatalf("revert: %v", err)
	}
	if rep.Version != "3.33.0" || rep.Patched || len(rep.Files) != 1 || rep.Files[0] != (adapters.File{Path: scriptRel, State: "removed"}) || len(rep.Warnings) != 1 || !strings.Contains(rep.Warnings[0], "nothing needed restoring") {
		t.Fatalf("report %+v", rep)
	}
	// the script holding the bridge key goes; Cursor's own files are untouched
	if _, err := os.Stat(filepath.Join(app, filepath.FromSlash(scriptRel))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s must be removed: %v", ScriptName, err)
	}
	delete(before, scriptRel)
	sameTree(t, before, snapshot(t, app))
	if _, err := os.Stat(backup); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the stale backup must be gone: %v", err)
	}
	if _, err := in.Revert(); !errors.Is(err, adapters.ErrNotPatched) {
		t.Fatalf("second revert: %v", err)
	}
}

func TestRevertRefusesAnUpdatedInstallThatStillLoadsTheBridge(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	apply(t, in)
	updateInPlace(t, app, "3.33.0", "")
	before := snapshot(t, app)
	_, err := in.Revert()
	if err == nil || !strings.Contains(err.Error(), "3.33.0") || !strings.Contains(err.Error(), "nothing restored") {
		t.Fatalf("want a refusal naming 3.33.0, got %v", err)
	}
	sameTree(t, before, snapshot(t, app))
	if _, err := os.Stat(filepath.Join(backup, manifestName)); err != nil {
		t.Fatalf("the backup must be kept: %v", err)
	}
}

func TestRegistered(t *testing.T) {
	for _, v := range []string{"3.32.24", "3.32.25"} {
		a, ok := adapters.For(v)
		if !ok || a.Version != v || a.NewInstaller == nil || a.ErrorKind == nil || a.TurnEnd == nil {
			t.Fatalf("%s adapter not registered", v)
		}
	}
}

// TestLaterBuildPatchesAndReverts: 3.32.25 takes the same patch, its
// backup records 3.32.25, and a 3.32.24 backup left by an in-place update
// is dropped by an explicit apply.
func TestLaterBuildPatchesAndReverts(t *testing.T) {
	app, backup := install(t)
	before := snapshot(t, app)
	in := New(app, backup)
	apply(t, in)
	updateInPlace(t, app, "3.32.25", read(t, filepath.Join(testdataApp(), filepath.FromSlash(htmlRel))))
	fixChecksum(t, app)
	if _, err := in.Rebuild(context.Background(), adapters.RebuildOptions{BridgeURL: url, Key: key}); err == nil {
		t.Fatal("a unit rebuild must leave an updated Cursor alone")
	}
	rep, err := in.Apply(adapters.ApplyOptions{BridgeURL: url, Key: key})
	if err != nil || rep.Version != "3.32.25" {
		t.Fatalf("apply on 3.32.25: %+v %v", rep, err)
	}
	if v := in.Verify(key); !v.OK() || v.Version != "3.32.25" {
		t.Fatalf("verify on 3.32.25: %+v", v)
	}
	m, err := in.readManifest()
	if err != nil || m.Version != "3.32.25" {
		t.Fatalf("manifest version %q %v", m.Version, err)
	}
	if _, err := in.Revert(); err != nil {
		t.Fatal(err)
	}
	after := snapshot(t, app)
	for rel, sum := range before {
		if rel != adapters.ProductJSON && after[rel] != sum {
			t.Fatalf("%s not restored", rel)
		}
	}
}

func testdataApp() string { return filepath.Join("testdata", "install", "resources", "app") }

// fixChecksum recomputes the html checksum after a test edited the file.
func fixChecksum(t *testing.T, app string) {
	t.Helper()
	pj := filepath.Join(app, "product.json")
	raw := read(t, pj)
	var product struct {
		Checksums map[string]string `json:"checksums"`
	}
	_ = json.Unmarshal([]byte(raw), &product)
	sum := checksum([]byte(read(t, filepath.Join(app, "out", filepath.FromSlash(htmlKey)))))
	raw = strings.Replace(raw, product.Checksums[htmlKey], sum, 1)
	if err := os.WriteFile(pj, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sortStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// A script from another tether build (or one edited since) fails verify
// with a hint to apply again; applying again fixes it.
func TestVerifySpotsAScriptFromAnotherBuild(t *testing.T) {
	app, backup := install(t)
	in := New(app, backup)
	apply(t, in)
	if rep := in.Verify(key); !rep.OK() {
		t.Fatalf("fresh apply: %+v", rep.Problems)
	}
	scriptPath := filepath.Join(app, filepath.FromSlash(scriptRel))
	current := fmt.Sprintf("const BRIDGE_PROTOCOL = %d;", adapters.BridgeProtocol)
	if !strings.Contains(read(t, scriptPath), current) {
		t.Fatalf("rendered script lacks %q", current)
	}
	old := strings.Replace(read(t, scriptPath), current, fmt.Sprintf("const BRIDGE_PROTOCOL = %d;", adapters.BridgeProtocol-1), 1)
	if err := os.WriteFile(scriptPath, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := in.Verify(key)
	found := false
	for _, p := range rep.Problems {
		found = found || strings.Contains(p, "another tether build")
	}
	if !found {
		t.Fatalf("verify missed the changed script: %+v", rep.Problems)
	}
	apply(t, in)
	if rep := in.Verify(key); !rep.OK() {
		t.Fatalf("after apply again: %+v", rep.Problems)
	}
}

// The backup belongs to the install it was taken from: pointed at another
// install (a wrong --app), revert and apply refuse and change nothing.
func TestBackupIsBoundToItsInstall(t *testing.T) {
	app, backup := install(t)
	apply(t, New(app, backup))
	manifestBefore := read(t, filepath.Join(backup, manifestName))
	if !strings.Contains(manifestBefore, `"app"`) {
		t.Fatalf("manifest must name its install: %s", manifestBefore)
	}
	other, _ := install(t)
	updateInPlace(t, other, "3.33.0", "") // another version, untagged: the stale path
	before := snapshot(t, other)
	if _, err := New(other, backup).Revert(); err == nil || !strings.Contains(err.Error(), "belongs to the install at") {
		t.Fatalf("revert of another install: %v", err)
	}
	sameTree(t, before, snapshot(t, other))
	third, _ := install(t) // same version, so apply reaches the backup
	beforeThird := snapshot(t, third)
	if _, err := New(third, backup).Apply(adapters.ApplyOptions{BridgeURL: url, Key: key}); err == nil || !strings.Contains(err.Error(), "belongs to the install at") {
		t.Fatalf("apply on another install: %v", err)
	}
	sameTree(t, beforeThird, snapshot(t, third))
	if got := read(t, filepath.Join(backup, manifestName)); got != manifestBefore {
		t.Fatal("the backup changed")
	}
	if rep, err := New(app, backup).Revert(); err != nil || len(rep.Files) == 0 {
		t.Fatalf("revert of the patched install: %+v %v", rep, err)
	}
}

func TestOtherInstallComparesPaths(t *testing.T) {
	in := New(filepath.Join("C:", "Users", "me", "cursor", "resources", "app"), t.TempDir())
	if err := in.otherInstall(manifest{}); err != nil {
		t.Fatalf("a manifest from before the app field is accepted: %v", err)
	}
	if err := in.otherInstall(manifest{App: in.app + string(filepath.Separator)}); err != nil {
		t.Fatalf("the same directory with a trailing separator: %v", err)
	}
	if err := in.otherInstall(manifest{App: filepath.Join(filepath.Dir(in.app), "elsewhere")}); err == nil {
		t.Fatal("another directory must be refused")
	}
	upper := strings.ToUpper(in.app)
	err := in.otherInstall(manifest{App: upper})
	if runtime.GOOS == "windows" && err != nil {
		t.Fatalf("Windows paths compare without case: %v", err)
	}
	if runtime.GOOS != "windows" && upper != in.app && err == nil {
		t.Fatal("elsewhere paths compare exactly")
	}
}
