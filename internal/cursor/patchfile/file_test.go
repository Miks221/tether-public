package patchfile

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestLoadMissingIsEmpty(t *testing.T) {
	f, err := Load(filepath.Join(t.TempDir(), "missing.json"))
	if err != nil || len(f.Features) != 0 || f.SignIdentity != "" || f.Resigned {
		t.Fatalf("%+v %v", f, err)
	}
}

func TestPatchStateExtensionMigrate(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name, body string
		ext        bool
		effective  []string
	}{
		{"old-on", `{"features":["molten-login"]}`, true, []string{"molten-login"}},
		{"old-empty", `{"features":[]}`, false, nil},
		{"old-null", `{"sign_identity":"x"}`, false, nil},
		{"explicit-off", `{"features":["molten-login"],"extension":false}`, false, nil},
		{"explicit-on", `{"features":[],"extension":true}`, true, nil},
	} {
		path := filepath.Join(dir, tc.name+".json")
		if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Load(path)
		if err != nil || f.Extension != tc.ext || len(f.Effective()) != len(tc.effective) {
			t.Fatalf("%s: %+v %v", tc.name, f, err)
		}
		for i, n := range tc.effective {
			if f.Effective()[i] != n {
				t.Fatalf("%s: effective %v", tc.name, f.Effective())
			}
		}
		if tc.name == "explicit-off" && (!f.Has("molten-login") || f.Active("molten-login")) {
			t.Fatalf("held tick: %+v", f)
		}
	}
	missing, err := Load(filepath.Join(dir, "missing.json"))
	if err != nil || missing.Extension {
		t.Fatalf("missing %+v %v", missing, err)
	}
	// Once saved the switch is explicit: an off switch over ticks stays off.
	path := filepath.Join(dir, "saved.json")
	if err := Save(path, File{Features: []string{"token-deliver"}, Extension: false}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), `"extension": false`) {
		t.Fatalf("saved %s", raw)
	}
	f, err := Load(path)
	if err != nil || f.Extension || !f.Has("token-deliver") {
		t.Fatalf("reload %+v %v", f, err)
	}
	if (File{Extension: true}).Equal(File{}) {
		t.Fatal("Equal ignores the switch")
	}
}

func TestLoadRejectsGroupOrOtherPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursor-patch.json")
	body := []byte("{\"features\":[\"molten-login\"]}\n")
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		f, err := Load(path)
		if err != nil || !f.Has("molten-login") {
			t.Fatalf("windows %+v %v", f, err)
		}
		return
	}
	if _, err := Load(path); err == nil {
		t.Fatal("0644 was read")
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := Load(path)
	if err != nil || !f.Has("molten-login") {
		t.Fatalf("%+v %v", f, err)
	}
}
