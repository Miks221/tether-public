package setup

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/config"
)

func TestNodeTomlEdits(t *testing.T) {
	const base = "# keep\n[listen]\nlocal = \"127.0.0.1:7421\"\n\n# cursor stays\n[cursor]\nwatch = false\n"
	path := filepath.Join(t.TempDir(), "node.toml")
	if err := os.WriteFile(path, []byte(base), 0o600); err != nil {
		t.Fatal(err)
	}

	changed, err := SetRelayURL(path, "wss://relay.example.com", "desk", false)
	if err != nil || !changed {
		t.Fatalf("append relay: changed %v err %v", changed, err)
	}
	text := readToml(t, path)
	for _, want := range []string{"# keep", "# cursor stays", `url = "wss://relay.example.com"`, `name = "desk"`, "[relay]"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
	cfg, err := config.Load(path)
	if err != nil || cfg.Relay.URL != "wss://relay.example.com" || cfg.Relay.Name != "desk" {
		t.Fatalf("loaded relay %+v err %v", cfg.Relay, err)
	}

	before := text
	changed, err = SetRelayURL(path, "wss://relay.example.com", "desk", true)
	if err != nil || changed {
		t.Fatalf("same url should not rewrite: changed %v err %v", changed, err)
	}
	if got := readToml(t, path); got != before {
		t.Fatalf("same url rewrote the file\n%s", got)
	}

	changed, err = SetRelayURL(path, "wss://other.example.com", "", false)
	if err != ErrNeedsConfirm || changed {
		t.Fatalf("differing url without replace: changed %v err %v", changed, err)
	}
	if got := readToml(t, path); got != before {
		t.Fatalf("unconfirmed replace wrote the file\n%s", got)
	}

	changed, err = SetRelayURL(path, "wss://other.example.com", "", true)
	if err != nil || !changed {
		t.Fatalf("replace url: changed %v err %v", changed, err)
	}
	text = readToml(t, path)
	if !strings.Contains(text, `url = "wss://other.example.com"`) || strings.Contains(text, "wss://relay.example.com") {
		t.Fatalf("url line not replaced\n%s", text)
	}
	if !strings.Contains(text, "# keep") || !strings.Contains(text, `name = "desk"`) {
		t.Fatalf("replace touched more than the url line\n%s", text)
	}

	withPush := text + "\n[push]\nenabled = false # leave this\n"
	if err := os.WriteFile(path, []byte(withPush), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = EnsurePushEnabled(path)
	if err != nil || changed {
		t.Fatalf("existing push table: changed %v err %v", changed, err)
	}
	if got := readToml(t, path); got != withPush {
		t.Fatalf("existing push table was rewritten\n%s", got)
	}

	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = EnsurePushEnabled(path)
	if err != nil || !changed {
		t.Fatalf("append push: changed %v err %v", changed, err)
	}
	text = readToml(t, path)
	if !strings.Contains(text, "[push]\nenabled = true\n") || !strings.Contains(text, "# keep") {
		t.Fatalf("push table not appended cleanly\n%s", text)
	}
	cfg, err = config.Load(path)
	if err != nil || !cfg.Push.Enabled {
		t.Fatalf("push enabled after load: %+v err %v", cfg.Push, err)
	}

	orig := readToml(t, path)
	changed, err = rewrite(path, func(s string) (string, bool, error) {
		return strings.Replace(s, `127.0.0.1:7421`, `0.0.0.0:1`, 1), true, nil
	})
	if err == nil || changed {
		t.Fatalf("rejected edit should restore: changed %v err %v", changed, err)
	}
	if got := readToml(t, path); got != orig {
		t.Fatalf("rejected edit was not restored\n%s", got)
	}

	const model = "name = \"keep\"\nbase_url = \"https://models.example.com\"\nkey_file = \"key\"\n"
	const commented = "# keep\n[relay]\nurl = \"wss://old.example.com\" # production\n[[models]]\n" + model + "url = \"wss://not-relay.example.com\"\n"
	if err := os.WriteFile(path, []byte(commented), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o640); err != nil {
		t.Fatal(err)
	}
	changed, err = SetRelayURL(path, "wss://new.example.com", "", true)
	if err != nil || !changed {
		t.Fatalf("replace commented url: changed %v err %v", changed, err)
	}
	text = readToml(t, path)
	if !strings.Contains(text, "url = \"wss://new.example.com\" # production") {
		t.Fatalf("trailing comment dropped\n%s", text)
	}
	if !strings.Contains(text, "url = \"wss://not-relay.example.com\"") || strings.Count(text, "wss://new.example.com") != 1 {
		t.Fatalf("array table url was rewritten\n%s", text)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o640 {
		t.Fatalf("mode %#o", fi.Mode().Perm())
	}
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".node.toml") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}

	const arrayFirst = "[relay]\n# none yet\n[[models]]\n" + model + "url = \"wss://not-relay.example.com\"\n"
	if err := os.WriteFile(path, []byte(arrayFirst), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err = SetRelayURL(path, "wss://new.example.com", "", true)
	if err != nil || !changed {
		t.Fatalf("insert before array table: changed %v err %v", changed, err)
	}
	text = readToml(t, path)
	if !strings.Contains(text, "url = \"wss://new.example.com\"") || !strings.Contains(text, "url = \"wss://not-relay.example.com\"") {
		t.Fatalf("array table swallowed the relay section\n%s", text)
	}
	cfg, err = config.Load(path)
	if err != nil || cfg.Relay.URL != "wss://new.example.com" {
		t.Fatalf("loaded %+v err %v", cfg.Relay, err)
	}
}

func readToml(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
