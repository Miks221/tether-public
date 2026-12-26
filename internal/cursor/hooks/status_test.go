package hooks

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// writeHooksFile writes a made-up hooks.json in a temporary folder.
func writeHooksFile(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hooks.json")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// beforePreToolUse is an install made before preToolUse was registered.
const beforePreToolUse = `{"version":1,"hooks":{
 "sessionStart":[{"command":"\"C:\\Program Files\\tether\\tether.exe\" hook sessionStart","timeout":5}],
 "afterAgentThought":[{"command":"\"C:\\Program Files\\tether\\tether.exe\" hook afterAgentThought","timeout":5}],
 "afterAgentResponse":[{"command":"\"C:\\Program Files\\tether\\tether.exe\" hook afterAgentResponse","timeout":5}],
 "postToolUse":[{"command":"python C:\\guard\\audit.py","timeout":5},{"command":"\"C:\\Program Files\\tether\\tether.exe\" hook postToolUse","timeout":5}],
 "stop":[{"command":"/usr/local/bin/tether hook stop --config /home/me/node.toml","timeout":5}],
 "preToolUse":[{"command":"python C:\\guard\\guard_shell.py","failClosed":true}]
}}`

func TestCheckFindsAnInstallThatLacksPreToolUse(t *testing.T) {
	p := writeHooksFile(t, beforePreToolUse)
	before, _ := os.ReadFile(p)
	fi, _ := os.Stat(p)
	st := Check([]string{p})
	if st.State != "out-of-date" || !slices.Equal(st.Missing, []string{PreToolUse, PostToolUseFailure, BeforeSubmitPrompt}) {
		t.Fatalf("status %+v", st)
	}
	if f := st.Files[0]; f.Error != "" || len(f.Events) != 5 || len(f.FailClosed) != 0 {
		t.Fatalf("file %+v (another hook's failClosed is not tether's)", f)
	}
	after, _ := os.ReadFile(p)
	fi2, _ := os.Stat(p)
	if !bytes.Equal(before, after) || !fi.ModTime().Equal(fi2.ModTime()) {
		t.Fatal("the hooks file was written")
	}
}

func TestCheckUpToDateUnsafeAndNotInstalled(t *testing.T) {
	snippet, err := InstallSnippet(`C:\Program Files\tether\tether.exe`, "")
	if err != nil {
		t.Fatal(err)
	}
	full := writeHooksFile(t, "\uFEFF"+string(snippet)) // saved with a BOM, as Notepad does
	if st := Check([]string{full}); st.State != "up-to-date" || len(st.Missing) != 0 {
		t.Fatalf("a full install %+v", st)
	}
	unsafe := writeHooksFile(t, `{"version":1,"hooks":{"preToolUse":[{"command":"tether hook preToolUse","failClosed":true}]}}`)
	if st := Check([]string{unsafe, full}); st.State != "unsafe" || !slices.Equal(st.Files[0].FailClosed, []string{PreToolUse}) {
		t.Fatalf("failClosed on tether's entry %+v", st)
	}
	misfiled := writeHooksFile(t, `{"version":1,"hooks":{"preToolUse":[{"command":"tether hook stop"}],"stop":[{"command":"tethered hook stop"}]}}`)
	none := filepath.Join(t.TempDir(), "absent.json")
	notJSON := writeHooksFile(t, "hooks: yes")
	st := Check([]string{misfiled, none, notJSON})
	if st.State != "not-installed" || len(st.Missing) != len(Registered) {
		t.Fatalf("status %+v", st)
	}
	if st.Files[0].Error != "" || len(st.Files[0].Events) != 0 || st.Files[1].Error != "cannot read: no such file" || st.Files[2].Error != "not a JSON object" {
		t.Fatalf("files %+v", st.Files)
	}
	// two files together: the user's and a project's
	part := writeHooksFile(t, `{"version":1,"hooks":{"beforeSubmitPrompt":[{"command":"tether hook beforeSubmitPrompt"}],"preToolUse":[{"command":"tether.exe hook preToolUse","timeout":1}],"postToolUseFailure":[{"command":"'/opt/tether' hook postToolUseFailure"}]}}`)
	old := writeHooksFile(t, beforePreToolUse)
	if st := Check([]string{old, part}); st.State != "up-to-date" {
		t.Fatalf("two files %+v", st)
	}
}
