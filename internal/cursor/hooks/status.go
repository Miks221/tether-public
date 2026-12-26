package hooks

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
)

// maxHooksFile bounds the hooks.json read by Check.
const maxHooksFile = 1 << 20

// tetherEntry finds the hook event a hooks.json command runs tether for:
// the tether binary (a bare name or a path, quoted or not), then hook, then
// the event.
var tetherEntry = regexp.MustCompile(`(?i)(?:^|[\s"'/\\])tether(?:\.exe)?["']?\s+hook\s+([A-Za-z]+)`)

// FileStatus is what one hooks file says of tether's entries.
type FileStatus struct {
	Path       string   `json:"path"`
	Error      string   `json:"error,omitempty"`       // the file could not be read as hooks.json
	Events     []string `json:"events"`                // registered hooks it has a tether entry for
	FailClosed []string `json:"fail_closed,omitempty"` // tether entries that set failClosed: a down node would block Cursor
}

// Status is what the hooks files read say together.
type Status struct {
	Files   []FileStatus `json:"files"`
	Missing []string     `json:"missing"` // registered hooks no file has a tether entry for
	State   string       `json:"state"`   // up-to-date | out-of-date | not-installed | unsafe
}

// Check reads hooks files (it never writes them) and reports which of the
// registered hooks have a tether entry. An install that lacks one, such as
// one made before preToolUse was registered, is out of date; one whose
// tether entry sets failClosed is unsafe.
func Check(paths []string) Status {
	st := Status{Files: []FileStatus{}, Missing: []string{}}
	have := map[string]bool{}
	unsafe := false
	for _, p := range paths {
		f := checkFile(p)
		for _, e := range f.Events {
			have[e] = true
		}
		unsafe = unsafe || len(f.FailClosed) > 0
		st.Files = append(st.Files, f)
	}
	for _, e := range Registered {
		if !have[e] {
			st.Missing = append(st.Missing, e)
		}
	}
	switch {
	case unsafe:
		st.State = "unsafe"
	case len(have) == 0:
		st.State = "not-installed"
	case len(st.Missing) > 0:
		st.State = "out-of-date"
	default:
		st.State = "up-to-date"
	}
	return st
}

func checkFile(path string) FileStatus {
	f := FileStatus{Path: path, Events: []string{}}
	fh, err := os.Open(path)
	if err != nil {
		f.Error = "cannot read: " + errWord(err)
		return f
	}
	defer fh.Close()
	raw, err := io.ReadAll(io.LimitReader(fh, maxHooksFile+1))
	switch {
	case err != nil:
		f.Error = "cannot read: " + errWord(err)
		return f
	case len(raw) > maxHooksFile:
		f.Error = fmt.Sprintf("larger than %d bytes", maxHooksFile)
		return f
	}
	raw, ok := DecodeInput(raw)
	if !ok {
		f.Error = "not a JSON object"
		return f
	}
	var doc struct {
		Hooks map[string][]struct {
			Command    string `json:"command"`
			FailClosed bool   `json:"failClosed"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		f.Error = "not hooks.json"
		return f
	}
	for _, event := range Registered {
		for _, e := range doc.Hooks[event] {
			m := tetherEntry.FindStringSubmatch(e.Command)
			if m == nil || m[1] != event {
				continue
			}
			if !slices.Contains(f.Events, event) {
				f.Events = append(f.Events, event)
			}
			if e.FailClosed && !slices.Contains(f.FailClosed, event) {
				f.FailClosed = append(f.FailClosed, event)
			}
		}
	}
	return f
}

func errWord(err error) string {
	switch {
	case os.IsNotExist(err):
		return "no such file"
	case os.IsPermission(err):
		return "permission denied"
	}
	return "unreadable"
}
