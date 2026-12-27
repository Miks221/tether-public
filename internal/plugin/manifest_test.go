package plugin

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/config"
)

func TestManifestValidation(t *testing.T) {
	execLine := "windows = \"bin/plug.exe\"\n"
	if runtime.GOOS == "darwin" {
		execLine = "darwin = \"bin/plug\"\n"
	} else if runtime.GOOS == "linux" {
		execLine = "linux = \"bin/plug\"\n"
	}
	base := func(body string) string {
		return "id = \"ab\"\nname = \"Demo\"\nversion = \"0.1.0\"\nmode = \"on-demand\"\npermissions = [\"cursor.info\"]\n[exec]\n" + execLine + body
	}
	ok := base("[[action]]\nname = \"go\"\ntitle = \"Go\"\nrisk = \"read\"\n")
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		toml string
	}{
		{"unknown key", ok + "extra = true\n"},
		{"short id", strings.Replace(ok, "id = \"ab\"", "id = \"a\"", 1)},
		{"bad id", strings.Replace(ok, "id = \"ab\"", "id = \"ab_c\"", 1)},
		{"bad mode", strings.Replace(ok, "mode = \"on-demand\"", "mode = \"always\"", 1)},
		{"bad permission", strings.Replace(ok, "cursor.info", "cursor.shell", 1)},
		{"duplicate permission", strings.Replace(ok, "permissions = [\"cursor.info\"]", "permissions = [\"cursor.info\", \"cursor.info\"]", 1)},
		{"absolute exec", strings.Replace(ok, "bin/plug.exe", "C:/plug.exe", 1)},
		{"parent exec", strings.Replace(ok, "bin/plug.exe", "../plug.exe", 1)},
		{"no action", strings.Replace(ok, "[[action]]\nname = \"go\"\ntitle = \"Go\"\nrisk = \"read\"\n", "", 1)},
		{"bad risk", strings.Replace(ok, "risk = \"read\"", "risk = \"maybe\"", 1)},
		{"long timeout", ok + "timeout = \"11m\"\n"},
		{"bad action name", strings.Replace(ok, "name = \"go\"", "name = \"Go\"", 1)},
		{"duplicate action", ok + "[[action]]\nname = \"go\"\ntitle = \"Again\"\nrisk = \"read\"\n"},
		{"patch on demand", ok + "[[patch_unit]]\nid = \"route\"\nfiles = [\"a.js\"]\nneeds = \"reload\"\n"},
		{"enum without values", ok + "[[action.param]]\nname = \"k\"\ntype = \"enum\"\n"},
		{"pattern on int", ok + "[[action.param]]\nname = \"n\"\ntype = \"int\"\npattern = \"[0-9]\"\n"},
		{"unknown exec os", ok + "[exec]\nfreebsd = \"bin/plug\"\n"},
		{"retry on demand", strings.Replace(ok, "cursor.info", "codex.retry", 1)},
	}
	// The absolute-exec replacement only matches the windows sample. On other
	// GOOS the line is different, so that case is rewritten below when needed.
	if runtime.GOOS != "windows" {
		cases[6].toml = strings.Replace(ok, "bin/plug", "/tmp/plug", 1)
		cases[7].toml = strings.Replace(ok, "bin/plug", "../plug", 1)
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Parse([]byte(tc.toml)); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	service := strings.Replace(ok, "mode = \"on-demand\"", "mode = \"service\"", 1)
	service = strings.Replace(service, "permissions = [\"cursor.info\"]", "permissions = [\"cursor.patch\"]", 1)
	service += "[[patch_unit]]\nid = \"route\"\nfiles = [\"ext/main.js\"]\nneeds = \"restart\"\n"
	if _, err := Parse([]byte(service)); err != nil {
		t.Fatal(err)
	}
	if _, err := Parse([]byte(service + "[[patch_unit]]\nid = \"own\"\nfiles = [\"product.json\"]\nneeds = \"reload\"\n")); err == nil {
		t.Fatal("a unit named product.json")
	}
	if _, err := Parse([]byte(strings.Replace(service, "ext/main.js", "out/vs/code/electron-sandbox/workbench/workbench.html", 1))); err == nil {
		t.Fatal("a unit named the workbench html")
	}
	tooMany := service
	for i := 0; i < 4; i++ {
		tooMany += "[[patch_unit]]\nid = \"u" + string(rune('a'+i)) + "\"\nfiles = [\"f.js\"]\nneeds = \"reload\"\n"
	}
	if _, err := Parse([]byte(tooMany)); err == nil {
		t.Fatal("five units")
	}
	var many strings.Builder
	many.WriteString("[[patch_unit]]\nid = \"wide\"\nneeds = \"reload\"\nfiles = [")
	for i := 0; i < 9; i++ {
		if i > 0 {
			many.WriteString(", ")
		}
		many.WriteString("\"f" + string(rune('0'+i)) + ".js\"")
	}
	many.WriteString("]\n")
	if _, err := Parse([]byte(service + many.String())); err == nil {
		t.Fatal("nine files")
	}
	fast := ok + "timeout = \"200ms\"\n"
	m, err := Parse([]byte(fast))
	if err != nil || m.Actions[0].Timeout != 200*time.Millisecond {
		t.Fatalf("timeout: %v %v", m.Actions[0].Timeout, err)
	}
	if got := m.Grantable(); len(got) != 1 || got[0] != "plugin.ab.go" {
		t.Fatalf("grantable: %v", got)
	}
}

func TestArgsAndLogSanitize(t *testing.T) {
	raw := []byte("id = \"ab\"\nname = \"Demo\"\nversion = \"1.2.3\"\nmode = \"on-demand\"\n[exec]\nwindows = \"bin/p.exe\"\ndarwin = \"bin/p\"\nlinux = \"bin/p\"\n[[action]]\nname = \"go\"\ntitle = \"Go\"\nrisk = \"spend\"\ntimeout = \"1s\"\n[[action.param]]\nname = \"account\"\ntype = \"string\"\npattern = \"^[a-f0-9]{4}$\"\nrequired = true\n[[action.param]]\nname = \"n\"\ntype = \"int\"\n[[action.param]]\nname = \"on\"\ntype = \"bool\"\n[[action.param]]\nname = \"kind\"\ntype = \"enum\"\nvalues = [\"a\", \"b\"]\n")
	m, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Grantable()) != 0 {
		t.Fatal("spend must not be grantable")
	}
	act := m.Actions[0]
	if _, err := act.checkArgs([]byte(`{"account":"abcd","n":"3","on":"true","kind":"a"}`)); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		`{"account":"zz","n":1}`,
		`{"account":"abcd","kind":"c"}`,
		`{"account":"abcd","extra":1}`,
		`{"n":1}`,
		`{"account":"abcd","n":1.5}`,
	} {
		if _, err := act.checkArgs([]byte(bad)); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	msg, fields := sanitizeLog(strings.Repeat("m", 200)+"\n", map[string]any{
		"api_key": "super-secret-value",
		"n":       float64(1),
		"ok":      true,
		"big":     strings.Repeat("z", 80),
		"nested":  map[string]any{"a": 1},
	})
	if len(msg) != 120 || strings.Contains(msg, "\n") {
		t.Fatalf("msg %q", msg)
	}
	if _, ok := fields["api_key"]; ok || fields["n"] != float64(1) || fields["ok"] != true {
		t.Fatalf("fields %#v", fields)
	}
	if _, ok := fields["big"]; ok || len(fields) != 2 {
		t.Fatalf("fields %#v", fields)
	}
}

func TestTreeHashTamperAndInstall(t *testing.T) {
	root := t.TempDir()
	writePluginFile(t, root, "plugin.toml", "id = \"ab\"\n")
	writePluginFile(t, root, "bin/p.exe", "one")
	writePluginFile(t, root, "note.txt", "aaa")
	h1, err := TreeHash(root)
	if err != nil || len(h1) != 64 {
		t.Fatal(err, h1)
	}
	h2, err := TreeHash(root)
	if err != nil || h1 != h2 {
		t.Fatalf("hash not stable: %s %s %v", h1, h2, err)
	}
	writePluginFile(t, root, "note.txt", "aab")
	h3, err := TreeHash(root)
	if err != nil || h3 == h1 {
		t.Fatalf("tampered tree hashed the same: %s", h3)
	}
	old := maxTreeBytes
	maxTreeBytes = 4
	t.Cleanup(func() { maxTreeBytes = old })
	if _, err := TreeHash(root); err == nil || !strings.Contains(err.Error(), "64") {
		t.Fatalf("size cap: %v", err)
	}
	maxTreeBytes = old

	if err := os.Symlink(filepath.Join(root, "note.txt"), filepath.Join(root, "link.txt")); err != nil {
		t.Logf("symlink not created (%v); skipping that check", err)
	} else if _, err := TreeHash(root); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("symlink: %v", err)
	}
	_ = os.Remove(filepath.Join(root, "link.txt"))

	cfg := testNode(t)
	var added, removed []string
	m, err := Open(Options{Node: cfg, OnActions: func(a, r []string) {
		added = append(added, a...)
		removed = append(removed, r...)
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	src := t.TempDir()
	toml := minimalTOML("ab", "0.1.0", "read")
	writePluginFile(t, src, "plugin.toml", toml)
	writePluginFile(t, src, "bin/p.exe", "bin")
	writePluginFile(t, src, "bin/p", "bin")
	if _, err := m.Install(src); err != nil {
		t.Fatal(err)
	}
	if !hasString(added, "plugin.ab.go") {
		t.Fatalf("dynamic actions: %v", added)
	}
	st, err := m.Status("ab")
	if err != nil {
		t.Fatal(err)
	}
	sum := st.(Summary)
	if sum.Status != statusStopped || !sum.Enabled || sum.Hash == "" {
		t.Fatalf("status: %+v", sum)
	}
	fi, err := os.Stat(cfg.PluginsIndexPath())
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("plugins.json mode %o", fi.Mode().Perm())
	}
	writePluginFile(t, filepath.Join(cfg.PluginsDir(), "ab"), "note.txt", "x")
	if _, err := m.Invoke(t.Context(), Caller{}, "plugin.ab.go", []byte(`{}`)); err == nil || !strings.Contains(err.Error(), "tampered") {
		t.Fatalf("invoke after tamper: %v", err)
	}
	tampered, err := m.Status("ab")
	if err != nil || tampered.(Summary).Status != statusTampered {
		t.Fatalf("status after tamper: %+v %v", tampered, err)
	}
	// restoring the tree (the extra file was not in the original hash) is a
	// new hash, so the install stays tampered until it is replaced.
	src2 := t.TempDir()
	writePluginFile(t, src2, "plugin.toml", minimalTOML("ab", "0.2.0", "read"))
	writePluginFile(t, src2, "bin/p.exe", "bin2")
	writePluginFile(t, src2, "bin/p", "bin2")
	if _, err := m.Install(src2); err != nil {
		t.Fatal(err)
	}
	again, _ := m.Status("ab")
	if again.(Summary).Version != "0.2.0" || again.(Summary).Status == statusTampered {
		t.Fatalf("replace: %+v", again)
	}
	if err := m.Disable("ab"); err != nil {
		t.Fatal(err)
	}
	if !hasString(removed, "plugin.ab.go") {
		t.Fatalf("disable did not drop the action: added %v removed %v", added, removed)
	}
	if err := m.Enable("ab"); err != nil {
		t.Fatal(err)
	}
	if err := m.Remove("ab"); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Status("ab"); err == nil {
		t.Fatal("removed plugin still listed")
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginsDir(), "ab")); !os.IsNotExist(err) {
		t.Fatalf("directory left behind: %v", err)
	}
}

func TestJobKeptForCallerOnly(t *testing.T) {
	m, err := Open(Options{Node: testNode(t)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	now := time.Now()
	m.opt.Now = func() time.Time { return now }
	origin := &job{
		id: "job_0123456789abcdef", plugin: "ab", action: "go", device: "dev_a", remote: true,
		started: now, done: now.Add(2 * time.Hour), state: jobDone, result: []byte(`{"message":"ok"}`),
	}
	m.mu.Lock()
	m.jobs[origin.id] = origin
	for i := 0; i < jobMax; i++ {
		id := "job_" + hexByte(i) + strings.Repeat("0", 14)
		m.jobs[id] = &job{id: id, plugin: "ab", action: "go", done: now.Add(time.Duration(i) * time.Second), state: jobDone}
	}
	m.mu.Unlock()
	if _, err := m.Job(Caller{Remote: true, Device: "dev_b"}, origin.id); err == nil || !strings.Contains(err.Error(), "no such job") {
		t.Fatalf("other device: %v", err)
	}
	if _, err := m.Job(Caller{Remote: true, Device: "dev_a"}, origin.id); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Job(Caller{}, origin.id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2*time.Hour + jobTTL + time.Second)
	if _, err := m.Job(Caller{}, origin.id); err == nil {
		t.Fatal("expired job still readable")
	}
}

func TestRemoteListIncludesPatchUnits(t *testing.T) {
	m, err := Open(Options{
		Node: testNode(t),
		PatchView: func() PatchView {
			return PatchView{Applied: []string{"ab/route"}, BridgeApplied: true}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	src := t.TempDir()
	const toml = "id = \"ab\"\nname = \"Demo\"\nversion = \"1.0.0\"\nmode = \"service\"\npermissions = [\"cursor.patch\"]\n[exec]\nwindows = \"bin/p.exe\"\ndarwin = \"bin/p\"\nlinux = \"bin/p\"\n[[action]]\nname = \"look\"\ntitle = \"Look\"\nrisk = \"read\"\n[[action]]\nname = \"pay\"\ntitle = \"Pay\"\nrisk = \"spend\"\n[[patch_unit]]\nid = \"route\"\nfiles = [\"ext/main.js\"]\nneeds = \"reload\"\n"
	writePluginFile(t, src, "plugin.toml", toml)
	writePluginFile(t, src, "bin/p.exe", "bin")
	writePluginFile(t, src, "bin/p", "bin")
	if _, err := m.Install(src); err != nil {
		t.Fatal(err)
	}
	got, err := m.List(Caller{Remote: true, Device: "dev_phone", Granted: func(string) bool { return false }})
	if err != nil {
		t.Fatal(err)
	}
	res, ok := got.(ListResult)
	if !ok || len(res.Plugins) != 1 {
		t.Fatalf("remote list: %+v", got)
	}
	p := res.Plugins[0]
	if p.ID != "ab" || len(p.Units) != 1 {
		t.Fatalf("remote list: %+v", p)
	}
	u := p.Units[0]
	if u.Unit != "route" || u.Enabled || !u.Applied || u.Needs != "reload" {
		t.Fatalf("unit: %+v", u)
	}
	if len(p.Actions) != 1 || p.Actions[0].Name != "look" || p.Actions[0].Granted || p.Actions[0].Risk != "read" {
		t.Fatalf("actions: %+v", p.Actions)
	}
	local, err := m.List(Caller{})
	if err != nil {
		t.Fatal(err)
	}
	var pay bool
	for _, a := range local.(ListResult).Plugins[0].Actions {
		if a.Name == "pay" && a.Risk == "spend" {
			pay = true
		}
	}
	if !pay || len(local.(ListResult).Plugins[0].Units) != 1 {
		t.Fatal("local list dropped the spend action or the unit")
	}
}

func TestPluginIDTetherReserved(t *testing.T) {
	cfg := testNode(t)
	m, err := Open(Options{Node: cfg})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.Close)
	src := t.TempDir()
	writePluginFile(t, src, "plugin.toml", minimalTOML("tether", "0.1.0", "read"))
	writePluginFile(t, src, "bin/p.exe", "bin")
	writePluginFile(t, src, "bin/p", "bin")
	if _, err := m.Install(src); err == nil || !strings.Contains(err.Error(), "reserved") {
		t.Fatalf("install: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cfg.PluginsDir(), "tether")); !os.IsNotExist(err) {
		t.Fatalf("reserved id was installed: %v", err)
	}
}

func testNode(t *testing.T) config.Node {
	t.Helper()
	root := t.TempDir()
	cfg := config.Default()
	cfg.Paths.Config = filepath.Join(root, "config")
	cfg.Paths.State = filepath.Join(root, "state")
	cfg.Cursor.StateDB = filepath.Join(root, "no.vscdb")
	cfg.Cursor.Executable = filepath.Join(root, "Cursor.exe")
	return cfg
}

func minimalTOML(id, version, risk string) string {
	exec := "windows = \"bin/p.exe\"\ndarwin = \"bin/p\"\nlinux = \"bin/p\"\n"
	return "id = \"" + id + "\"\nname = \"Demo\"\nversion = \"" + version + "\"\nmode = \"on-demand\"\npermissions = [\"cursor.info\"]\n[exec]\n" + exec +
		"[[action]]\nname = \"go\"\ntitle = \"Go\"\nrisk = \"" + risk + "\"\n"
}

func writePluginFile(t *testing.T, root, rel, body string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func hasString(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func hexByte(i int) string {
	const digits = "0123456789abcdef"
	return string([]byte{digits[i>>4], digits[i&0xf]})
}
