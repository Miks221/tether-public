package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/featureop"
	"github.com/Miks221/tether-public/internal/cursor/launch"
	"github.com/Miks221/tether-public/internal/cursor/patchfile"
	"github.com/Miks221/tether-public/internal/protocol"
)

const fixtureIdentity = "Fixture Sign Identity"

const featureEngineRel = "molten/dist/engine/engine.cjs"

func featureEngineBody() []byte { return []byte("engine-original-v1\nANCHOR-ONCE\n") }

func featureSum(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type signScript struct {
	mu           sync.Mutex
	calls        [][]string
	signedEnts   []string
	matches      int
	badAfterSign bool
	failVerify   bool
	signed       int
	onSign       func()
}

func (s *signScript) Run(_ context.Context, name string, args []string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, append([]string{name}, args...))
	if adHoc(args) {
		return nil, errors.New("ad-hoc sign")
	}
	if strings.HasSuffix(name, "security") {
		var b strings.Builder
		for i := 0; i < s.matches; i++ {
			fmt.Fprintf(&b, "  %d) AAAA %q\n", i+1, fixtureIdentity)
		}
		return []byte(b.String()), nil
	}
	if containsArg(args, "--sign") {
		s.signed++
		for i, a := range args {
			if a == "--entitlements" && i+1 < len(args) {
				raw, _ := os.ReadFile(args[i+1])
				s.signedEnts = append(s.signedEnts, string(raw))
			}
		}
		if hook := s.onSign; hook != nil {
			s.onSign = nil
			s.mu.Unlock()
			hook()
			s.mu.Lock()
		}
		return []byte("signed\n"), nil
	}
	if containsArg(args, "--verify") {
		if s.failVerify {
			return []byte("invalid signature\n"), errors.New("exit status 1")
		}
		return []byte("valid on disk\n"), nil
	}
	path := args[len(args)-1]
	if containsArg(args, "--xml") {
		return []byte(featureEntXML(path)), nil
	}
	ident := featureIdent(path)
	if s.badAfterSign && s.signed > 0 {
		ident = "fixture.changed"
	}
	return []byte("Identifier=" + ident + "\nCodeDirectory v=1 flags=0x10000(runtime) hashes=1\nAuthority=" + fixtureIdentity + "\n"), nil
}

func (s *signScript) signPaths() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		for i, a := range c {
			if a == "--sign" && i+1 < len(c) {
				out = append(out, c[len(c)-1])
			}
		}
	}
	return out
}

func adHoc(args []string) bool {
	for i, a := range args {
		if (a == "--sign" || a == "-s") && i+1 < len(args) && (args[i+1] == "-" || args[i+1] == "") {
			return true
		}
		if a == "-s" {
			return true
		}
	}
	return false
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func featureIdent(path string) string {
	switch {
	case strings.HasSuffix(path, "libfixture.dylib"):
		return "fixture.lib"
	case strings.HasSuffix(path, "chrome_crashpad_handler"):
		return "fixture.crashpad"
	case strings.HasSuffix(path, "ShipIt"):
		return "fixture.shipit"
	case strings.HasSuffix(path, "Fixture.app"):
		return "fixture.app"
	default:
		return "fixture.nested"
	}
}

func featureEntXML(path string) string {
	switch {
	case strings.HasSuffix(path, "Fixture.app"):
		return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>fixture.entitlement.one</key><true/><key>fixture.entitlement.two</key><true/></dict></plist>
`
	case strings.HasSuffix(path, ".dylib"):
		return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>fixture.entitlement.library</key><true/></dict></plist>
`
	default:
		return `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict></dict></plist>
`
	}
}

func featureBundle(t *testing.T, cfg *config.Node) (bundle, app string) {
	t.Helper()
	root := t.TempDir()
	exe := filepath.Join(root, "Cursor")
	bundle = root
	if runtime.GOOS == "darwin" {
		bundle = filepath.Join(root, "Fixture.app")
		exe = filepath.Join(bundle, "Contents", "MacOS", "Cursor")
	}
	if err := os.MkdirAll(filepath.Dir(exe), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg.Cursor.Executable = exe
	app = launch.AppDir(exe)
	src := filepath.Join("..", "cursor", "adapters", "v3_32_24", "testdata", "install", "resources", "app")
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		out := filepath.Join(app, rel)
		if d.IsDir() {
			return os.MkdirAll(out, 0o700)
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(out, raw, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(app, filepath.FromSlash(featureEngineRel))
	if err := os.MkdirAll(filepath.Dir(engine), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(engine, featureEngineBody(), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "darwin" {
		for _, rel := range []string{
			"Contents/Frameworks/Electron Framework.framework/Versions/A/Libraries/libfixture.dylib",
			"Contents/Frameworks/Electron Framework.framework/Versions/A/Helpers/chrome_crashpad_handler",
			"Contents/Frameworks/Squirrel.framework/Versions/A/Resources/ShipIt",
		} {
			p := filepath.Join(bundle, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			payload := []byte("m")
			if strings.HasSuffix(p, ".dylib") {
				payload = append([]byte{0xCF, 0xFA, 0xED, 0xFE}, payload...)
			}
			if err := os.WriteFile(p, payload, 0o755); err != nil {
				t.Fatal(err)
			}
		}
		jsonPath := filepath.Join(bundle, "Contents", "Frameworks", "Electron Framework.framework", "Versions", "A", "Libraries", "vk_swiftshader_icd.json")
		if err := os.WriteFile(jsonPath, []byte("{\"file_format_version\":\"1.0.0\"}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{
			"Contents/Frameworks/Electron Framework.framework",
			"Contents/Frameworks/Mantle.framework",
			"Contents/Frameworks/ReactiveObjC.framework",
			"Contents/Frameworks/Squirrel.framework",
			"Contents/Frameworks/Cursor Helper.app",
			"Contents/Frameworks/Cursor Helper (GPU).app",
			"Contents/Frameworks/Cursor Helper (Plugin).app",
			"Contents/Frameworks/Cursor Helper (Renderer).app",
		} {
			if err := os.MkdirAll(filepath.Join(bundle, rel), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	return bundle, app
}

func moltenFeature() adapters.Feature {
	sum := featureSum(featureEngineBody())
	return adapters.Feature{
		Name:  "molten-login",
		Files: []string{featureEngineRel},
		Builds: map[string]map[string]string{
			"3.32.24": {featureEngineRel: sum},
			"3.32.25": {featureEngineRel: sum},
		},
		Anchor: func(string, []byte) int { return 1 },
		Transform: func(rel string, original []byte) ([]byte, error) {
			return append(append([]byte{}, original...), []byte("/*fixture*/\n")...), nil
		},
	}
}

func startFeatureNode(t *testing.T, run featureop.Command) (*Node, *fakeCursor, string, string) {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	var bundle, app string
	n, _ := startBridgeNodeLogs(t, func(c *config.Node) {
		bundle, app = featureBundle(t, c)
	})
	cur := &fakeCursor{running: true, pid: 42}
	n.SetCursor(cur)
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{moltenFeature()} },
		run:     run,
		goos:    "darwin",
	})
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	return n, cur, bundle, app
}

func saveIdentity(t *testing.T, n *Node, id string, features []string) {
	t.Helper()
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{Features: features, Extension: true, SignIdentity: id}); err != nil {
		t.Fatal(err)
	}
}

func engineNow(t *testing.T, app string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(app, filepath.FromSlash(featureEngineRel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func assertNoAdHoc(t *testing.T, s *signScript) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.calls {
		if adHoc(c) {
			t.Fatalf("ad-hoc sign: %q", c)
		}
	}
}

func TestCursorPatchFeatureGrant(t *testing.T) {
	script := &signScript{matches: 1}
	var app string
	n, _, srv := startRemote(t, func(c *config.Node) {
		_, app = featureBundle(t, c)
	})
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{moltenFeature()} },
		run:     script.Run,
		goos:    "darwin",
	})
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	saveIdentity(t, n, fixtureIdentity, nil)
	before := engineNow(t, app)
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	refused(t, cl.do(signed(n, id, "cursor.patch.feature", `{"name":"molten-login","on":true}`)))
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.Any}, nil); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "cursor.patch.feature", `{"name":"molten-login","on":true}`)))
	if engineNow(t, app) != before || script.signed != 0 {
		t.Fatal("unauthorized call wrote or signed")
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.CursorPatchFeature}, nil); err != nil {
		t.Fatal(err)
	}
	res := cl.do(signed(n, id, "cursor.patch.feature", `{"name":"molten-login","on":true}`))
	if !res.OK {
		t.Fatalf("named grant: %+v", res)
	}
	var got map[string]any
	if json.Unmarshal(res.Result, &got) != nil || got["status"] != adapters.FeaturePendingRestart {
		t.Fatalf("result %s", res.Result)
	}
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("feature was not written")
	}
	if strings.Contains(string(res.Result), fixtureIdentity) {
		t.Fatal("identity echoed")
	}
	assertNoAdHoc(t, script)
}

func TestCursorPatchFeatureAuth(t *testing.T) {
	script := &signScript{matches: 1}
	var app string
	n, _, srv := startRemote(t, func(c *config.Node) {
		_, app = featureBundle(t, c)
	})
	if runtime.GOOS != "darwin" {
		t.Skip("feature resign tests run on darwin")
	}
	n.setFeatureHooks(&featureHooks{
		catalog: func(string) []adapters.Feature { return []adapters.Feature{moltenFeature()} },
		run:     script.Run,
		goos:    "darwin",
	})
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{SignIdentity: fixtureIdentity}); err != nil {
		t.Fatal(err)
	}
	before := engineNow(t, app)
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	cl := dialRemote(t, srv)
	extOn := `{"name":"extension","on":true}`
	refused(t, cl.do(signed(n, id, "cursor.patch.feature", extOn)))
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.Any}, nil); err != nil {
		t.Fatal(err)
	}
	refused(t, cl.do(signed(n, id, "cursor.patch.feature", extOn)))
	refused(t, cl.do(signed(n, id, "cursor.patch.feature", `{"name":"molten-login","on":true}`)))
	if engineNow(t, app) != before || script.signed != 0 {
		t.Fatal("unauthorized call wrote or signed")
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.CursorPatchFeature}, nil); err != nil {
		t.Fatal(err)
	}
	// A third refusal closes the connection.
	cl = dialRemote(t, srv)
	for _, name := range []string{"fixture-feature", "Extension", "*"} {
		res := cl.do(signed(n, id, "cursor.patch.feature", `{"name":`+jsonString(name)+`,"on":true}`))
		if res.OK || res.Error == nil || res.Error.Code != protocol.CodeBadRequest {
			t.Fatalf("%q: %+v", name, res)
		}
	}
	answer := func(res protocol.Response) map[string]any {
		t.Helper()
		var got map[string]any
		if !res.OK || json.Unmarshal(res.Result, &got) != nil {
			t.Fatalf("result %+v", res)
		}
		return got
	}
	got := answer(cl.do(signed(n, id, "cursor.patch.feature", `{"name":"molten-login","on":true}`)))
	if got["status"] != adapters.FeatureHeld || got["restarted"] != false {
		t.Fatalf("tick under an off switch: %v", got)
	}
	if engineNow(t, app) != before || script.signed != 0 {
		t.Fatal("tick under an off switch rebuilt")
	}
	st := statusOf(t, n)
	if st.PatchExtension == nil || *st.PatchExtension || len(st.PatchFeatures) != 4 ||
		st.PatchFeatures["molten-login"] != adapters.FeatureHeld || st.PatchFeatures["molten-model-chip"] != adapters.FeatureOff {
		t.Fatalf("status %v %v", st.PatchFeatures, st.PatchExtension)
	}
	got = answer(cl.do(signed(n, id, "cursor.patch.feature", extOn)))
	if got["name"] != "extension" || got["status"] != "on" || got["restarted"] != false {
		t.Fatalf("switch on: %v", got)
	}
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("switch on did not write the ticked point")
	}
	st = statusOf(t, n)
	if st.PatchExtension == nil || !*st.PatchExtension || st.PatchFeatures["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("status %v %v", st.PatchFeatures, st.PatchExtension)
	}
	n.patchMu.Lock()
	res := cl.do(signed(n, id, "cursor.patch.feature", `{"name":"extension","on":false}`))
	n.patchMu.Unlock()
	if res.OK || res.Error == nil || res.Error.Code != protocol.CodeUnavailable || !strings.Contains(res.Error.Message, "busy") {
		t.Fatalf("busy: %+v", res)
	}
	got = answer(cl.do(signed(n, id, "cursor.patch.feature", `{"name":"extension","on":false}`)))
	if got["status"] != "off" {
		t.Fatalf("switch off: %v", got)
	}
	if engineNow(t, app) != before {
		t.Fatal("switch off did not restore the engine")
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || f.Extension || !f.Has("molten-login") {
		t.Fatalf("switch off lost the tick: %+v %v", f, err)
	}
	if strings.Contains(string(res.Result), fixtureIdentity) {
		t.Fatal("identity echoed")
	}
	assertNoAdHoc(t, script)
}

func TestPatchFeatureNameExact(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	before := engineNow(t, app)
	keyBefore, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	for _, name := range []string{"fixture-feature", "Molten-Login", "", "token_deliver"} {
		_, err := call(t, n, "cursor.patch.feature", `{"name":`+jsonString(name)+`,"on":true}`)
		if code(err) != protocol.CodeBadRequest {
			t.Fatalf("%q: %v", name, err)
		}
	}
	if _, err := call(t, n, "cursor.patch", `{"op":"apply","name":"molten-login","on":true}`); err != nil {
		t.Fatal(err)
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || len(f.Features) != 0 {
		t.Fatalf("cursor.patch toggled a feature: %+v %v", f, err)
	}
	if engineNow(t, app) != before {
		t.Fatal("bad name wrote the engine")
	}
	if _, err := call(t, n, "cursor.hold", `{"for":"45m","reason":"maintenance"}`); err != nil && code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	_, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "held") {
		t.Fatalf("hold: %v", err)
	}
	for _, args := range []string{`{"name":"extension","on":false}`, `{"name":"extension","on":true,"restart":true}`} {
		_, err = call(t, n, "cursor.patch.feature", args)
		if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "held") {
			t.Fatalf("hold %s: %v", args, err)
		}
	}
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{SignIdentity: fixtureIdentity}); err != nil {
		t.Fatal(err)
	}
	_, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if code(err) != protocol.CodeUnavailable || !strings.Contains(err.Error(), "held") {
		t.Fatalf("hold, tick under an off switch: %v", err)
	}
	if f, _ := patchfile.Load(n.cfg.CursorPatchPath()); f.Has("molten-login") || f.Extension {
		t.Fatalf("hold recorded: %+v", f)
	}
	if engineNow(t, app) != before {
		t.Fatal("hold wrote the engine")
	}
	_ = keyBefore
}

// The switch with a confirmed restart: the ticked point is written and
// Cursor restarts once.
func TestExtensionOnRestarts(t *testing.T) {
	script := &signScript{matches: 1}
	n, cur, _, app := startFeatureNode(t, script.Run)
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{Features: []string{"molten-login"}, SignIdentity: fixtureIdentity}); err != nil {
		t.Fatal(err)
	}
	var res any
	var err error
	for i := 0; i < 250; i++ {
		res, err = call(t, n, "cursor.patch.feature", `{"name":"extension","on":true,"restart":true}`)
		if err == nil || !strings.Contains(err.Error(), "busy") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatal(err)
	}
	ans, _ := res.(map[string]any)
	if ans["status"] != "on" || ans["restarted"] != true {
		t.Fatalf("answer %v", ans)
	}
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("ticked point was not written")
	}
	cur.mu.Lock()
	restarts := cur.restarts
	cur.mu.Unlock()
	if restarts != 1 {
		t.Fatalf("restarts %d", restarts)
	}
}

func TestResignUsesConfiguredIdentity(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	out, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("engine was not patched")
	}
	want := []string{
		"libfixture.dylib",
		"chrome_crashpad_handler",
		"ShipIt",
		"Electron Framework.framework",
		"Mantle.framework",
		"ReactiveObjC.framework",
		"Squirrel.framework",
		"Cursor Helper.app",
		"Cursor Helper (GPU).app",
		"Cursor Helper (Plugin).app",
		"Cursor Helper (Renderer).app",
		"Fixture.app",
	}
	got := script.signPaths()
	if len(got) != len(want) {
		t.Fatalf("sign paths %d: %q", len(got), bases(got))
	}
	for i, path := range got {
		if !strings.HasSuffix(path, want[i]) {
			t.Fatalf("sign %d = %s, want suffix %s", i, path, want[i])
		}
		if !strings.Contains(path, bundle) {
			t.Fatal(path)
		}
		if strings.Contains(path, "vk_swiftshader") || strings.HasSuffix(path, ".json") {
			t.Fatalf("signed non-Mach-O %s", path)
		}
	}
	raw, _ := json.Marshal(out)
	st := status(t, n)
	blob, _ := json.Marshal(st)
	if strings.Contains(string(raw)+string(blob), fixtureIdentity) {
		t.Fatal("identity echoed in status")
	}
	if st.Resign != "ready" || st.PatchFeatures["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("status %+v %+v", st.Resign, st.PatchFeatures)
	}
	assertNoAdHoc(t, script)
	for _, c := range script.calls {
		for i, a := range c {
			if a == "--sign" && c[i+1] != fixtureIdentity {
				t.Fatalf("sign arg %q", c[i+1])
			}
		}
	}
}

func bases(paths []string) []string {
	out := make([]string, len(paths))
	for i, p := range paths {
		out[i] = filepath.Base(p)
	}
	return out
}

func TestResignRefusesUnknownIdentity(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	before := engineNow(t, app)
	keyBefore, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	for _, id := range []string{"", "-", "--", "-Fixture", "Fixture\nSign", "Fixture\rSign"} {
		saveIdentity(t, n, id, nil)
		script.calls = nil
		_, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
		if code(err) != protocol.CodeUnavailable {
			t.Fatalf("%q: %v", id, err)
		}
		if len(script.calls) != 0 {
			t.Fatalf("%q reached the signer: %q", id, script.calls)
		}
	}
	saveIdentity(t, n, fixtureIdentity, nil)
	script.matches = 0
	_, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if code(err) != protocol.CodeUnavailable || script.signed != 0 {
		t.Fatalf("missing: %v signed %d", err, script.signed)
	}
	script.matches = 2
	_, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if code(err) != protocol.CodeUnavailable || script.signed != 0 {
		t.Fatalf("ambiguous: %v signed %d", err, script.signed)
	}
	if engineNow(t, app) != before {
		t.Fatal("refused identity wrote the engine")
	}
	keyAfter, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	if string(keyAfter) != string(keyBefore) {
		t.Fatal("refused identity rotated the bridge key")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if len(f.Features) != 0 {
		t.Fatalf("status changed: %+v", f.Features)
	}
	assertNoAdHoc(t, script)
}

func TestResignPreservesRuntimeAndEntitlements(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	if _, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`); err != nil {
		t.Fatal(err)
	}
	var mainEnt, libEnt, helperSigned bool
	for _, ent := range script.signedEnts {
		switch {
		case strings.Contains(ent, "fixture.entitlement.one"):
			mainEnt = true
			if strings.Contains(ent, "fixture.entitlement.library") {
				t.Fatal("main entitlements include the library key")
			}
		case strings.Contains(ent, "fixture.entitlement.library"):
			libEnt = true
			if strings.Contains(ent, "fixture.entitlement.one") {
				t.Fatal("library entitlements include the main key")
			}
		}
	}
	if !mainEnt || !libEnt {
		t.Fatalf("entitlements captured: %q", script.signedEnts)
	}
	for _, path := range script.signPaths() {
		if strings.Contains(path, "Helper") {
			helperSigned = true
		}
	}
	if !helperSigned {
		t.Fatal("helper was not signed")
	}
	for _, c := range script.calls {
		if !containsArg(c, "--sign") {
			continue
		}
		path := c[len(c)-1]
		hasEnt := containsArg(c, "--entitlements")
		hasRun := containsArg(c, "--options") && containsArg(c, "runtime")
		if !hasRun {
			t.Fatalf("runtime dropped: %q", c)
		}
		if strings.Contains(path, "Helper") && hasEnt {
			t.Fatalf("helper inherited entitlements: %q", c)
		}
		if strings.HasSuffix(path, "Fixture.app") && !hasEnt {
			t.Fatal("main lost its entitlements")
		}
	}
	bad := &signScript{matches: 1, badAfterSign: true}
	n2, _, _, app2 := startFeatureNode(t, bad.Run)
	saveIdentity(t, n2, fixtureIdentity, nil)
	before := engineNow(t, app2)
	_, err := call(t, n2, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if err == nil {
		t.Fatal("mismatched runtime was accepted")
	}
	if engineNow(t, app2) != before {
		t.Fatal("failed verify left the patched bytes")
	}
	_ = app
}

func TestRevertRestoresBytesNotPublisherSignature(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	if _, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`); err != nil {
		t.Fatal(err)
	}
	original := featureEngineBody()
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || !f.Resigned {
		t.Fatalf("file %+v %v", f, err)
	}
	in, version, _ := n.adapterInstaller()
	signed := script.signed
	err = featureop.Guard(context.Background(), featureop.GuardRequest{
		GOOS: "darwin", Bundle: bundle, Identity: f.SignIdentity, Resigned: true,
		Order: featureop.OrderFor(version), SnapDir: n.cfg.Paths.State, Run: script.Run,
	}, func() error {
		_, rerr := in.Revert()
		return rerr
	})
	if err != nil {
		t.Fatal(err)
	}
	if engineNow(t, app) != string(original) {
		t.Fatal("revert did not restore the engine")
	}
	if script.signed <= signed {
		t.Fatal("revert did not resign")
	}
	kind, official := featureop.SignatureKind(context.Background(), bundle, f.SignIdentity, true, script.Run)
	if kind != "configured" || official {
		t.Fatalf("signature %s official %v", kind, official)
	}
	if strings.Contains(kind, fixtureIdentity) {
		t.Fatal("identity echoed")
	}
	assertNoAdHoc(t, script)
}

func TestAutoReapplyOnCursorUpdated(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	bumpCursorVersion(t, app)
	n.featureAfterCheck("3.32.25", adapters.Report{Status: "cursor-updated", Version: "3.32.25"})
	if strings.Contains(engineNow(t, app), "/*fixture*/") || script.signed != 0 {
		t.Fatal("generating wrote the package")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "generating" {
		t.Fatalf("wait %+v", f)
	}
	n.mu.Lock()
	n.generating["c"] = false
	n.mu.Unlock()
	keyBefore, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	n.featureRetry()
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("idle reapply did not patch")
	}
	keyAfter, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	if string(keyAfter) == string(keyBefore) {
		t.Fatal("reapply did not rotate the bridge key")
	}
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.Status["molten-login"] != adapters.FeaturePendingRestart || f.AutoVersion != "3.32.25" || f.AutoWait != "" {
		t.Fatalf("after reapply %+v", f)
	}
	signed := script.signed
	n.featureAfterCheck("3.32.25", adapters.Report{Status: "cursor-updated", Version: "3.32.25"})
	if script.signed != signed {
		t.Fatal("same version was resigned again")
	}
	assertNoAdHoc(t, script)
}

// The install lock is already held when a generating reapply is noticed.
// featureAfterCheck waits for that lock and still records the wait, and
// does not write the package.
func TestAutoReapplyRecordsWaitWhileInstallLockHeld(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	lk, err := n.lockAndRecover(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	released := false
	release := func() {
		if !released {
			released = true
			lk.Release()
		}
	}
	t.Cleanup(release)
	bumpCursorVersion(t, app)
	before := engineNow(t, app)
	script.mu.Lock()
	signed := script.signed
	script.mu.Unlock()
	entered := make(chan struct{})
	var once sync.Once
	setBeforeWait(n, func() { once.Do(func() { close(entered) }) })
	t.Cleanup(func() { setBeforeWait(n, nil) })
	done := make(chan struct{})
	go func() {
		n.featureAfterCheck("3.32.25", adapters.Report{Status: "cursor-updated", Version: "3.32.25"})
		close(done)
	}()
	select {
	case <-done:
		release()
		t.Fatal("featureAfterCheck returned while the install lock was held")
	case <-entered:
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("featureAfterCheck did not wait for the install lock")
	}
	script.mu.Lock()
	signedNow := script.signed
	script.mu.Unlock()
	if engineNow(t, app) != before || signedNow != signed {
		release()
		t.Fatal("lock holder saw a write")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "" {
		release()
		t.Fatalf("wait saved while the lock was held: %+v", f)
	}
	release()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("featureAfterCheck did not finish after the lock was released")
	}
	script.mu.Lock()
	signedAfter := script.signed
	script.mu.Unlock()
	if engineNow(t, app) != before || signedAfter != signed {
		t.Fatal("generating wrote the package")
	}
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "generating" || f.AutoVersion != "" || f.AutoAttempt != "" {
		t.Fatalf("wait %+v", f)
	}
}

// Generating with an uncommitted snapshot: noteFeatureWait only writes
// AutoWait and leaves bundle bytes alone.
func TestAutoReapplyWaitWhileGeneratingDoesNotRestoreSnapshot(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	n.mu.Lock()
	n.generating["c"] = true
	n.mu.Unlock()
	_, version, _ := n.adapterInstaller()
	before := engineNow(t, app)
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	crashAfterCommit(t, n, bundle, app, before+"/*fixture*/\n", patchfile.File{
		Features: []string{"molten-login"}, Extension: true, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	waited := false
	setBeforeWait(n, func() { waited = true })
	t.Cleanup(func() { setBeforeWait(n, nil) })
	n.noteFeatureWait("generating", version)
	if !waited {
		t.Fatal("noteFeatureWait did not record through the wait hook")
	}
	crashed := before + "/*fixture*/\n"
	if engineNow(t, app) != crashed {
		t.Fatal("generating wait restored bundle bytes")
	}
	if left := snapshotsBeside(t, n, bundle); len(left) == 0 {
		t.Fatal("snapshot was removed while still generating")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "generating" || f.AutoVersion != "" {
		t.Fatalf("wait %+v", f)
	}
	f.AutoWait = ""
	if err := patchfile.Save(n.cfg.CursorPatchPath(), f); err != nil {
		t.Fatal(err)
	}
	n.setOwedWait("generating", version)
	n.persistOwedWait()
	if engineNow(t, app) != crashed {
		t.Fatal("persistOwedWait restored bundle bytes while generating")
	}
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "generating" {
		t.Fatalf("owed wait %+v", f)
	}
}

// Maintenance hold with an uncommitted snapshot: noteFeatureWait only
// writes AutoWait and leaves bundle bytes alone.
func TestAutoReapplyWaitWhileHeldDoesNotRestoreSnapshot(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	if _, err := call(t, n, "cursor.hold", `{"for":"45m","reason":"maintenance"}`); err != nil && code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	_, version, _ := n.adapterInstaller()
	before := engineNow(t, app)
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	crashAfterCommit(t, n, bundle, app, before+"/*fixture*/\n", patchfile.File{
		Features: []string{"molten-login"}, Extension: true, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	waited := false
	setBeforeWait(n, func() { waited = true })
	t.Cleanup(func() { setBeforeWait(n, nil) })
	n.noteFeatureWait("held", version)
	if !waited {
		t.Fatal("noteFeatureWait did not record through the wait hook")
	}
	if engineNow(t, app) != before+"/*fixture*/\n" {
		t.Fatal("hold wait restored bundle bytes")
	}
	if left := snapshotsBeside(t, n, bundle); len(left) == 0 {
		t.Fatal("snapshot was removed while still held")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "held" || f.AutoVersion != "" {
		t.Fatalf("wait %+v", f)
	}
}

// Owed wait persistence under maintenance hold does not restore bundle bytes.
func TestAutoReapplyPersistOwedWhileHeldDoesNotRestoreSnapshot(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	if _, err := call(t, n, "cursor.hold", `{"for":"45m","reason":"maintenance"}`); err != nil && code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	_, version, _ := n.adapterInstaller()
	before := engineNow(t, app)
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	crashAfterCommit(t, n, bundle, app, before+"/*fixture*/\n", patchfile.File{
		Features: []string{"molten-login"}, Extension: true, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	n.setOwedWait("held", version)
	n.persistOwedWait()
	if engineNow(t, app) != before+"/*fixture*/\n" {
		t.Fatal("persistOwedWait restored bundle bytes while held")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "held" {
		t.Fatalf("wait %+v", f)
	}
}

// A conversation starts generating while the reapply waits for the install
// lock, with an uncommitted snapshot left. Under the lock the reapply sees
// it, records the wait and puts no bytes back. Once idle, featureRetry
// restores the snapshot and reapplies.
func TestAutoReapplyRechecksBusyUnderInstallLock(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	setGenerating := func(on bool) {
		n.mu.Lock()
		n.generating["c"] = on
		n.mu.Unlock()
	}
	setGenerating(true)
	bumpCursorVersion(t, app)
	_, version, _ := n.adapterInstaller()
	original := engineNow(t, app)
	crashed := original + "/*fixture*/\n"
	n.patchMu.Lock()
	crashAfterCommit(t, n, bundle, app, crashed, patchfile.File{
		Features: []string{"molten-login"}, Extension: true, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	n.patchMu.Unlock()
	script.mu.Lock()
	signed := script.signed
	script.mu.Unlock()
	setBeforeLock(n, func() { setGenerating(true) })
	t.Cleanup(func() { setBeforeLock(n, nil) })
	setGenerating(false)
	n.patchMu.Lock()
	n.reapplyLocked(version)
	n.patchMu.Unlock()
	script.mu.Lock()
	signedNow := script.signed
	script.mu.Unlock()
	if engineNow(t, app) != crashed || signedNow != signed {
		t.Fatal("reapply wrote the package after generating began")
	}
	if left := snapshotsBeside(t, n, bundle); len(left) == 0 {
		t.Fatal("snapshot was restored while generating")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "generating" || f.AutoAttempt == version || f.AutoVersion == version {
		t.Fatalf("wait %+v", f)
	}

	setBeforeLock(n, nil)
	setGenerating(false)
	n.featureRetry()
	if got := engineNow(t, app); got != crashed {
		t.Fatalf("idle reapply package %q", got)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoVersion != version || f.AutoWait != "" || f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("after idle reapply %+v", f)
	}
	assertNoAdHoc(t, script)
}

// A check that read product.json before the update reaches the install
// lock after the reapply for the new version is done. Its wait and its
// reapply are decided for the version installed now, so the done reapply
// is kept: AutoVersion stays, no wait is written, nothing is resigned and
// a later settle does not mark the feature failed.
func TestAutoReapplyStaleVersionKeepsDoneReapply(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	bumpCursorVersion(t, app)
	_, version, _ := n.adapterInstaller()
	n.featureAfterCheck(version, adapters.Report{Status: "cursor-updated", Version: version})
	n.patchMu.Lock()
	n.patchMu.Unlock()
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoVersion != version || f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("reapply %+v", f)
	}
	script.mu.Lock()
	signed := script.signed
	script.mu.Unlock()
	n.noteFeatureWait("generating", "3.32.24")
	n.patchMu.Lock()
	n.reapplyLocked("3.32.24")
	n.patchMu.Unlock()
	n.checkAdapter()
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoVersion != version || f.AutoWait != "" || f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("stale version changed the done reapply: %+v", f)
	}
	script.mu.Lock()
	signedNow := script.signed
	script.mu.Unlock()
	if signedNow != signed {
		t.Fatal("stale version resigned again")
	}
}

func TestAutoReapplySkipsMaintenancePause(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	if _, err := call(t, n, "cursor.hold", `{"for":"45m","reason":"maintenance"}`); err != nil && code(err) != protocol.CodeUnavailable {
		t.Fatal(err)
	}
	keyBefore, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	before := engineNow(t, app)
	bumpCursorVersion(t, app)
	n.featureAfterCheck("3.32.25", adapters.Report{Status: "cursor-updated", Version: "3.32.25"})
	if engineNow(t, app) != before || script.signed != 0 {
		t.Fatal("hold wrote the package")
	}
	keyAfter, _ := os.ReadFile(n.cfg.BridgeKeyPath())
	if string(keyAfter) != string(keyBefore) {
		t.Fatal("hold rotated the bridge key")
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.AutoWait != "held" || f.AutoVersion != "" {
		t.Fatalf("wait %+v", f)
	}
}

func TestPatchApplyRefusesWhenSwitchCannotBeRead(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, app := startFeatureNode(t, script.Run)
	before := engineNow(t, app)
	bridge := filepath.Join(app, filepath.FromSlash(adapters.WorkbenchHTML))
	raw, err := os.ReadFile(bridge)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cfg.CursorPatchPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, n, "cursor.patch", `{"op":"apply"}`); err == nil {
		t.Fatal("apply wrote after a switch file that cannot be read")
	}
	after, err := os.ReadFile(bridge)
	if err != nil || string(after) != string(raw) || engineNow(t, app) != before {
		t.Fatal("bundle changed")
	}
}

func TestStartupRestoresBundleSnapOnce(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	f.AutoAttempt = "3.32.24"
	f.Status = map[string]string{"molten-login": adapters.FeaturePendingRestart}
	if err := patchfile.Save(n.cfg.CursorPatchPath(), f); err != nil {
		t.Fatal(err)
	}
	if _, err := featureop.Take(bundle, ""); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(app, filepath.FromSlash(featureEngineRel))
	if err := os.WriteFile(engine, []byte("damaged"), 0o644); err != nil {
		t.Fatal(err)
	}
	n.checkAdapter()
	if engineNow(t, app) != string(featureEngineBody()) {
		t.Fatalf("engine %q", engineNow(t, app))
	}
	parent := filepath.Dir(bundle)
	ents, err := os.ReadDir(parent)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			t.Fatalf("snapshot kept: %s", e.Name())
		}
	}
	f, err = patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || f.Status["molten-login"] != adapters.FeatureFailed || f.AutoVersion != "" || f.AutoAttempt != "3.32.24" {
		t.Fatalf("after recover %+v %v", f, err)
	}
	signed := script.signed
	n.featureAfterCheck("3.32.24", adapters.Report{Status: "cursor-updated", Version: "3.32.24"})
	if script.signed != signed || strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatal("the unfinished attempt was written again")
	}
}

func TestSignFailureKeepsBridgeKey(t *testing.T) {
	script := &signScript{matches: 1, badAfterSign: true}
	n, _, _, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	keyBefore, err := os.ReadFile(n.cfg.BridgeKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(app, filepath.FromSlash(adapters.BridgeScript))
	bodyBefore, err := os.ReadFile(bridge)
	if err != nil {
		t.Fatal(err)
	}
	hexKey := strings.TrimSpace(string(keyBefore))
	if !strings.Contains(string(bodyBefore), hexKey) {
		t.Fatal("bridge script does not match bridge.key")
	}
	_, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if err == nil || !strings.Contains(err.Error(), "resign did not verify") {
		t.Fatalf("sign: %v", err)
	}
	keyAfter, err := os.ReadFile(n.cfg.BridgeKeyPath())
	if err != nil || string(keyAfter) != string(keyBefore) {
		t.Fatalf("bridge.key changed: %q %v", keyAfter, err)
	}
	bodyAfter, err := os.ReadFile(bridge)
	if err != nil || string(bodyAfter) != string(bodyBefore) || !strings.Contains(string(bodyAfter), hexKey) {
		t.Fatal("bridge script no longer matches bridge.key")
	}
	raw, err := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	in, _, _ := n.adapterInstaller()
	if in == nil {
		t.Fatal("no installer")
	}
	if !in.Verify(raw).Patched {
		t.Fatal("bridge script is gone")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(n.cfg.BridgeKeyPath()), ".bridge.key.*")); len(left) != 0 {
		t.Fatalf("temporary keys left: %v", left)
	}
}

func TestStartupDropsCommittedSnapshot(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	if _, err := featureop.Take(bundle, ""); err != nil {
		t.Fatal(err)
	}
	engine := filepath.Join(app, filepath.FromSlash(featureEngineRel))
	if err := os.WriteFile(engine, []byte("signed-build"), 0o644); err != nil {
		t.Fatal(err)
	}
	var snapDir string
	ents, err := os.ReadDir(filepath.Dir(bundle))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
			snapDir = filepath.Join(filepath.Dir(bundle), e.Name())
		}
	}
	if snapDir == "" {
		t.Fatal("no snapshot")
	}
	if err := os.WriteFile(filepath.Join(snapDir, featureop.SnapCommittedName), []byte("committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n.checkAdapter()
	if engineNow(t, app) != "signed-build" {
		t.Fatal("startup restored a committed snapshot")
	}
	if _, err := os.Lstat(snapDir); !os.IsNotExist(err) {
		t.Fatalf("committed snapshot kept: %v", err)
	}
}

func TestStatusReportsUnreadablePatchFile(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, _, _ := startFeatureNode(t, script.Run)
	if err := os.WriteFile(n.cfg.CursorPatchPath(), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	features, ext, resign := n.patchFeatureView(context.Background())
	if features != nil || ext != nil || resign != "unreadable" {
		t.Fatalf("features %v extension %v resign %s", features, ext, resign)
	}
	if strings.Contains(resign, fixtureIdentity) {
		t.Fatal("identity echoed")
	}
}

func TestFeatureSignFailureIsNotAnIdentityRefusal(t *testing.T) {
	n, _, _, app := startFeatureNode(t, func(_ context.Context, name string, args []string) ([]byte, error) {
		if strings.HasSuffix(name, "security") {
			return []byte("  1) AAAA \"Fixture Sign Identity\"\n"), nil
		}
		if containsArg(args, "-dv") {
			return []byte("not a signature\n"), errors.New("codesign")
		}
		return []byte("ok\n"), nil
	})
	before := engineNow(t, app)
	saveIdentity(t, n, "", nil)
	_, err := call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if err == nil || !strings.Contains(err.Error(), "sign identity refused") || strings.Contains(err.Error(), fixtureIdentity) {
		t.Fatalf("identity: %v", err)
	}
	saveIdentity(t, n, fixtureIdentity, nil)
	_, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true}`)
	if err == nil || !strings.Contains(err.Error(), "resign did not verify") || strings.Contains(err.Error(), "sign identity refused") || strings.Contains(err.Error(), fixtureIdentity) {
		t.Fatalf("sign: %v", err)
	}
	if engineNow(t, app) != before {
		t.Fatal("failed sign wrote the engine")
	}
}

func verifyNow(t *testing.T, n *Node) adapters.Report {
	t.Helper()
	key, err := config.ReadKeyFile(n.cfg.BridgeKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	in, _, _ := n.adapterInstaller()
	if in == nil {
		t.Fatal("no installer")
	}
	return in.Verify(key)
}

// featureCall retries while the node's own adapter check, kicked by the
// previous call, still holds patchMu.
func featureCall(t *testing.T, n *Node, args string) error {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, err := call(t, n, "cursor.patch.feature", args)
		if err == nil || !strings.Contains(err.Error(), "busy") || time.Now().After(deadline) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func snapshotsBeside(t *testing.T, n *Node, bundle string) []string {
	t.Helper()
	var out []string
	for _, dir := range []string{filepath.Dir(bundle), n.cfg.Paths.State} {
		ents, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), ".tether-bundle-snap-") {
				out = append(out, filepath.Join(dir, e.Name()))
			}
		}
	}
	return out
}

// A failed signature after a rebuild puts the backup manifest back with the
// bundle: the next on or off is not refused as changed by something else,
// and verify does not report a written file changed.
func TestFeatureSignFailureLeavesManifestInStep(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	original := engineNow(t, app)

	script.failVerify = true
	if err := featureCall(t, n, `{"name":"molten-login","on":true}`); err == nil || !strings.Contains(err.Error(), "resign did not verify") {
		t.Fatalf("first on: %v", err)
	}
	if rep := verifyNow(t, n); !rep.OK() || engineNow(t, app) != original {
		t.Fatalf("after a failed first on: %v %q", rep.Problems, engineNow(t, app))
	}

	script.failVerify = false
	if err := featureCall(t, n, `{"name":"molten-login","on":true}`); err != nil {
		t.Fatal(err)
	}
	patched := engineNow(t, app)
	if !strings.Contains(patched, "/*fixture*/") {
		t.Fatal("feature was not written")
	}

	script.failVerify = true
	if err := featureCall(t, n, `{"name":"molten-login","on":false}`); err == nil || !strings.Contains(err.Error(), "resign did not verify") {
		t.Fatalf("failed off: %v", err)
	}
	if engineNow(t, app) != patched {
		t.Fatalf("failed off left %q", engineNow(t, app))
	}
	if rep := verifyNow(t, n); !rep.OK() {
		t.Fatalf("verify after a failed off: %v", rep.Problems)
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || !f.Has("molten-login") {
		t.Fatalf("switch after a failed off: %+v %v", f, err)
	}

	script.failVerify = false
	if err := featureCall(t, n, `{"name":"molten-login","on":false}`); err != nil {
		t.Fatalf("off after a failed off: %v", err)
	}
	if engineNow(t, app) != original {
		t.Fatalf("off left %q", engineNow(t, app))
	}
	if rep := verifyNow(t, n); !rep.OK() {
		t.Fatalf("verify after off: %v", rep.Problems)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
	assertNoAdHoc(t, script)
}

// A crash after Commit renamed bridge.key and saved cursor-patch.json, and
// before the committed marker, is undone at the next start: the bundle,
// the backup, bridge.key and cursor-patch.json all go back, so the bridge
// script and bridge.key still match.
func TestStartupRollsBackKeyWithBundle(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	keyBefore, err := os.ReadFile(n.cfg.BridgeKeyPath())
	if err != nil {
		t.Fatal(err)
	}
	bridge := filepath.Join(app, filepath.FromSlash(adapters.BridgeScript))
	scriptBefore, err := os.ReadFile(bridge)
	if err != nil {
		t.Fatal(err)
	}
	manifest := filepath.Join(n.cfg.PatchBackupDir(), "3.32.24", "manifest.json")
	manifestBefore, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := featureop.Take(bundle, n.cfg.Paths.State, n.featureSides()...); err != nil {
		t.Fatal(err)
	}
	oldHex := strings.TrimSpace(string(keyBefore))
	newHex := strings.Repeat("ab", 32)
	if err := os.WriteFile(bridge, bytes.ReplaceAll(scriptBefore, []byte(oldHex), []byte(newHex)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, filepath.FromSlash(featureEngineRel)), []byte("signed-new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(n.cfg.BridgeKeyPath(), []byte(newHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(manifest, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{
		Features: []string{"molten-login"}, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	}); err != nil {
		t.Fatal(err)
	}
	n.checkAdapter()
	if raw, _ := os.ReadFile(n.cfg.BridgeKeyPath()); string(raw) != string(keyBefore) {
		t.Fatalf("bridge.key %q", raw)
	}
	if raw, _ := os.ReadFile(bridge); string(raw) != string(scriptBefore) {
		t.Fatal("bridge script was not restored")
	}
	if raw, _ := os.ReadFile(manifest); string(raw) != string(manifestBefore) {
		t.Fatal("backup manifest was not restored")
	}
	if engineNow(t, app) != string(featureEngineBody()) {
		t.Fatalf("engine %q", engineNow(t, app))
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || len(f.Features) != 0 || f.Resigned || f.SignIdentity != fixtureIdentity {
		t.Fatalf("switch %+v %v", f, err)
	}
	if rep := verifyNow(t, n); !rep.OK() {
		t.Fatalf("verify: %v", rep.Problems)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// A write by another process (here a Guard the node does not run) holds the
// bundle lock while it signs. The node's start-up recovery leaves that
// snapshot alone, and the write finishes as signed.
func TestCheckAdapterLeavesAnotherWritersSnapshot(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	_, version, _ := n.adapterInstaller()
	signing := make(chan struct{})
	proceed := make(chan struct{})
	script.mu.Lock()
	script.onSign = func() {
		close(signing)
		<-proceed
	}
	script.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		done <- featureop.Guard(context.Background(), featureop.GuardRequest{
			GOOS: "darwin", Bundle: bundle, Identity: fixtureIdentity, WillWrite: true,
			Order: featureop.OrderFor(version), SnapDir: n.cfg.Paths.State,
			Sides: n.featureSides(), Run: script.Run,
		}, func() error {
			return os.WriteFile(filepath.Join(app, filepath.FromSlash(featureEngineRel)), []byte("other-writer"), 0o644)
		})
	}()
	<-signing
	n.checkAdapter()
	if engineNow(t, app) != "other-writer" {
		t.Fatalf("recovery wrote over a snapshot in use: %q", engineNow(t, app))
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 1 {
		t.Fatalf("snapshot in use: %v", left)
	}
	close(proceed)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if engineNow(t, app) != "other-writer" {
		t.Fatalf("after the write %q", engineNow(t, app))
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

func setBeforeLock(n *Node, hook func()) {
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks.beforeLock = hook
	rt.mu.Unlock()
}

func setBeforeWait(n *Node, hook func()) {
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks.beforeWait = hook
	rt.mu.Unlock()
}

// The command line turns the feature off while the node starts an
// automatic reapply for the updated Cursor. The node reads cursor-patch.json
// only once it holds the install lock, so it sees the feature off and
// writes nothing: the package and the switch agree, and nothing is marked
// failed.
func TestAutoReapplyRaceWithFeatureOffKeepsBundleAndSwitchInStep(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, []string{"molten-login"})
	setGenerating := func(on bool) {
		n.mu.Lock()
		n.generating["c"] = on
		n.mu.Unlock()
	}
	setGenerating(true)
	bumpCursorVersion(t, app)
	_, version, _ := n.adapterInstaller()
	original := engineNow(t, app)

	signing := make(chan struct{})
	proceed := make(chan struct{})
	var unblock sync.Once
	release := func() { unblock.Do(func() { close(proceed) }) }
	t.Cleanup(release)
	script.mu.Lock()
	script.onSign = func() {
		close(signing)
		<-proceed
	}
	script.mu.Unlock()
	offDone := make(chan error, 1)
	go func() {
		offDone <- featureop.Guard(context.Background(), featureop.GuardRequest{
			GOOS: "darwin", Bundle: bundle, Identity: fixtureIdentity, Resigned: true,
			Order: featureop.OrderFor(version), SnapDir: n.cfg.Paths.State,
			Sides: n.featureSides(), Run: script.Run,
			Commit: func() error {
				return patchfile.Save(n.cfg.CursorPatchPath(), patchfile.File{SignIdentity: fixtureIdentity, Resigned: true})
			},
		}, func() error { return nil })
	}()
	<-signing

	waiting := make(chan struct{})
	var once sync.Once
	setBeforeLock(n, func() { once.Do(func() { close(waiting) }) })
	setGenerating(false)
	reapplyDone := make(chan struct{})
	go func() {
		n.featureAfterCheck(version, adapters.Report{Status: "cursor-updated", Version: version})
		close(reapplyDone)
	}()
	select {
	case <-waiting:
	case <-reapplyDone:
		release()
		t.Fatal("reapply did not wait for the install lock")
	case <-time.After(10 * time.Second):
		release()
		t.Fatal("reapply did not start")
	}
	time.Sleep(200 * time.Millisecond)
	release()
	if err := <-offDone; err != nil {
		t.Fatal(err)
	}
	<-reapplyDone
	setBeforeLock(n, nil)
	n.patchMu.Lock()
	n.patchMu.Unlock()

	if engineNow(t, app) != original || strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatalf("package written for a feature that is off: %q", engineNow(t, app))
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil {
		t.Fatal(err)
	}
	if f.Has("molten-login") || f.AutoAttempt == version {
		t.Fatalf("switch %+v", f)
	}
	for name, st := range f.Status {
		if st == adapters.FeatureFailed {
			t.Fatalf("%s marked failed", name)
		}
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// crashAfterCommit leaves what a write that stopped after its Commit and
// before the committed marker leaves: a snapshot of the state now, then
// the engine and cursor-patch.json as that write saved them.
func crashAfterCommit(t *testing.T, n *Node, bundle, app, engine string, f patchfile.File) {
	t.Helper()
	if _, err := featureop.Take(bundle, n.cfg.Paths.State, n.featureSides()...); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, filepath.FromSlash(featureEngineRel)), []byte(engine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := patchfile.Save(n.cfg.CursorPatchPath(), f); err != nil {
		t.Fatal(err)
	}
}

// rebuildWhileHolding runs cursor.patch apply's rebuild with patchMu held,
// after a checkAdapter that patchMu makes skip its recovery.
func rebuildWhileHolding(t *testing.T, n *Node, app, crashed string) {
	t.Helper()
	n.patchMu.Lock()
	defer n.patchMu.Unlock()
	n.checkAdapter()
	if engineNow(t, app) != crashed {
		t.Fatal("checkAdapter recovered while apply held patchMu")
	}
	if err := n.rebuild(context.Background(), true); err != nil {
		t.Fatal(err)
	}
}

// The snapshot holds the feature off; the write that crashed saved it on
// and resigned. apply restores before it plans, so the package and the
// switch both end off.
func TestApplyRestoresSnapshotBeforePlanningOff(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	original := engineNow(t, app)
	crashed := original + "/*fixture*/\n"
	crashAfterCommit(t, n, bundle, app, crashed, patchfile.File{
		Features: []string{"molten-login"}, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	rebuildWhileHolding(t, n, app, crashed)
	if engineNow(t, app) != original {
		t.Fatalf("package %q, switch is off", engineNow(t, app))
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || len(f.Features) != 0 || f.Resigned {
		t.Fatalf("switch %+v %v", f, err)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// The other way: the snapshot holds the feature on and resigned, the write
// that crashed saved it off. apply restores first, and the package and the
// switch both end on.
func TestApplyRestoresSnapshotBeforePlanningOn(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	if err := featureCall(t, n, `{"name":"molten-login","on":true}`); err != nil {
		t.Fatal(err)
	}
	crashed := string(featureEngineBody())
	crashAfterCommit(t, n, bundle, app, crashed, patchfile.File{SignIdentity: fixtureIdentity, Resigned: true})
	rebuildWhileHolding(t, n, app, crashed)
	if !strings.Contains(engineNow(t, app), "/*fixture*/") {
		t.Fatalf("package %q, switch is on", engineNow(t, app))
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || !f.Has("molten-login") || !f.Resigned {
		t.Fatalf("switch %+v %v", f, err)
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
	assertNoAdHoc(t, script)
}

// An automatic reapply restores the snapshot before it decides. Restored,
// the feature is off: nothing is written, nothing is marked failed, and
// the version is not recorded as attempted.
func TestAutoReapplyRestoresSnapshotBeforeDeciding(t *testing.T) {
	script := &signScript{matches: 1}
	n, _, bundle, app := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	bumpCursorVersion(t, app)
	_, version, _ := n.adapterInstaller()
	original := engineNow(t, app)
	crashAfterCommit(t, n, bundle, app, original+"/*fixture*/\n", patchfile.File{
		Features: []string{"molten-login"}, SignIdentity: fixtureIdentity, Resigned: true,
		Status: map[string]string{"molten-login": adapters.FeaturePendingRestart},
	})
	n.featureAfterCheck(version, adapters.Report{Status: "cursor-updated", Version: version})
	n.patchMu.Lock()
	n.patchMu.Unlock()
	if engineNow(t, app) != original {
		t.Fatalf("package %q, switch is off", engineNow(t, app))
	}
	f, err := patchfile.Load(n.cfg.CursorPatchPath())
	if err != nil || len(f.Features) != 0 || f.AutoAttempt == version || f.AutoVersion == version {
		t.Fatalf("switch %+v %v", f, err)
	}
	for name, st := range f.Status {
		if st == adapters.FeatureFailed {
			t.Fatalf("%s marked failed", name)
		}
	}
	if left := snapshotsBeside(t, n, bundle); len(left) != 0 {
		t.Fatalf("snapshots left: %v", left)
	}
}

// cursor.patch.feature restarts Cursor, then finds the install lock held.
// The answer still says restarted, without an error, and the next lock
// holder saves applied.
func TestFeatureRestartKeepsRestartedWhenLockIsBusy(t *testing.T) {
	script := &signScript{matches: 1}
	n, cur, _, _ := startFeatureNode(t, script.Run)
	saveIdentity(t, n, fixtureIdentity, nil)
	var held *featureop.Lock
	rt := n.frt()
	rt.mu.Lock()
	rt.hooks.afterRestart = func() {
		lk, err := featureop.LockInstall(context.Background(), n.cursorAppDir(), n.cfg.Paths.State)
		if err != nil {
			t.Error(err)
			return
		}
		held = lk
	}
	rt.mu.Unlock()
	var res any
	var err error
	for i := 0; i < 250; i++ {
		res, err = call(t, n, "cursor.patch.feature", `{"name":"molten-login","on":true,"restart":true}`)
		if err == nil || !strings.Contains(err.Error(), "busy") {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		t.Fatalf("restart answer: %v", err)
	}
	if held == nil {
		t.Fatal("lock was not taken after the restart")
	}
	ans, _ := res.(map[string]any)
	if ans["restarted"] != true || ans["status"] != adapters.FeaturePendingRestart {
		t.Fatalf("answer %v", ans)
	}
	cur.mu.Lock()
	restarts := cur.restarts
	cur.mu.Unlock()
	if restarts != 1 {
		t.Fatalf("restarts %d", restarts)
	}
	f, _ := patchfile.Load(n.cfg.CursorPatchPath())
	if f.Status["molten-login"] != adapters.FeaturePendingRestart {
		t.Fatalf("status under another holder's lock: %+v", f)
	}
	held.Release()
	n.checkAdapter()
	f, _ = patchfile.Load(n.cfg.CursorPatchPath())
	if f.Status["molten-login"] != adapters.FeatureApplied || !f.Has("molten-login") {
		t.Fatalf("status after the next holder: %+v", f)
	}
}

func bumpCursorVersion(t *testing.T, app string) {
	t.Helper()
	src := filepath.Join("..", "cursor", "adapters", "v3_32_24", "testdata", "install", "resources", "app")
	for _, rel := range []string{"product.json", filepath.FromSlash(adapters.WorkbenchHTML)} {
		raw, err := os.ReadFile(filepath.Join(src, rel))
		if err != nil {
			t.Fatal(err)
		}
		if rel == "product.json" {
			raw = bytes.Replace(raw, []byte(`"version": "3.32.24"`), []byte(`"version": "3.32.25"`), 1)
			if !bytes.Contains(raw, []byte(`"version": "3.32.25"`)) {
				t.Fatal("version was not rewritten")
			}
		}
		if err := os.WriteFile(filepath.Join(app, rel), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}
