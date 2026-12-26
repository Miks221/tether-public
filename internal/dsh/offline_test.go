package dsh

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

var offlineID = regexp.MustCompile(`^session-[0-9a-f-]{36}$`).MatchString

const (
	sessA = "session-11111111-1111-4111-8111-111111111111"
	sessB = "session-22222222-2222-4222-8222-222222222222"
	sessC = "session-33333333-3333-4333-8333-333333333333"
	sessD = "session-44444444-4444-4444-8444-444444444444"
)

func testEvents(t *testing.T) []json.RawMessage {
	t.Helper()
	raw, err := os.ReadFile("testdata/session.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Events []json.RawMessage `json:"events"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc.Events
}

// writeSession puts one session file under home as DSH lays it out, one
// zstd frame per appended line; cut drops that many bytes off the end.
func writeSession(t *testing.T, home, name string, head map[string]any, events []json.RawMessage, cut int) string {
	t.Helper()
	id, _ := head["id"].(string)
	dir := filepath.Join(home, "sessions", "--work-app--", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	var packed []byte
	line, _ := json.Marshal(head)
	packed = enc.EncodeAll(append(line, '\n'), packed)
	for _, e := range events {
		packed = enc.EncodeAll(append(append([]byte{}, e...), '\n'), packed)
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, packed[:len(packed)-cut], 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeCache(t *testing.T, home, id, body string) {
	t.Helper()
	dir := filepath.Join(home, "storages", "session_projcache", "sessions")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, id+".json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestOfflineListAndProject(t *testing.T) {
	home := t.TempDir()
	events := testEvents(t)
	head := func(id string, version int) map[string]any {
		return map[string]any{"type": "session", "version": version, "id": id, "createdAt": 900, "cwd": "/work/app"}
	}
	writeSession(t, home, "session.v4.jsonl.zstd", head(sessA, 4), events, 0)
	writeCache(t, home, sessA, `{"record":{"rows":{"title":{"val":"Cached title"},"sessionListMetadata":{"val":{"lastPromptAt":5000}}}}}`)
	// before format 4 the file has another name; with no cache row the title is folded from the log
	writeSession(t, home, "session.jsonl.zstd", head(sessB, 0), events, 0)
	sub := head(sessC, 4)
	sub["origin"] = "subagent"
	writeSession(t, home, "session.v4.jsonl.zstd", sub, events, 0)
	writeSession(t, home, "session.v4.jsonl.zstd", head(sessD, 9), events, 0)
	// a link where a session file should be is not followed
	linkDir := filepath.Join(home, "sessions", "--work-app--", "session-55555555-5555-4555-8555-555555555555")
	if err := os.MkdirAll(linkDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, "sessions", "--work-app--", sessA, "session.v4.jsonl.zstd"), filepath.Join(linkDir, "session.v4.jsonl.zstd")); err != nil {
		t.Skip("no symlinks here")
	}

	same := func(a, b string) bool { return a == b }
	rows := OfflineList(home, "", 50, offlineID, same)
	if len(rows) != 2 || rows[0].ID != sessA || rows[0].Title != "Cached title" || rows[0].UpdatedAt != 5000 || rows[0].Workspace != "/work/app" {
		t.Fatalf("rows %+v", rows)
	}
	if rows[1].ID != sessB || rows[1].Title != "Build" || rows[1].UpdatedAt != 900 {
		t.Fatalf("older format row %+v", rows[1])
	}
	if got := OfflineList(home, "/elsewhere", 50, offlineID, same); len(got) != 0 {
		t.Fatalf("workspace filter %+v", got)
	}

	p, err := OfflineProject(home, sessA)
	if err != nil || len(p.Bubbles) != 4 || p.Title != "Build" || p.Generating || p.Asks != nil {
		t.Fatalf("project %+v %v", p, err)
	}
	for _, id := range []string{sessC, sessD, "session-55555555-5555-4555-8555-555555555555", "session-66666666-6666-4666-8666-666666666666"} {
		if _, err := OfflineProject(home, id); err == nil {
			t.Fatalf("%s was read", id)
		}
	}
}

// A file DSH was writing when it stopped keeps what came before the cut.
func TestOfflineProjectCutFile(t *testing.T) {
	home := t.TempDir()
	events := testEvents(t)
	long := json.RawMessage(`{"type":"user/message","seq":20,"time":3000,"data":{"id":"u9","content":[{"type":"text","text":"` + strings.Repeat("x", 4000) + `"}],"source":{"kind":"user"}}}`)
	writeSession(t, home, "session.v4.jsonl.zstd", map[string]any{"type": "session", "version": 4, "id": sessA, "createdAt": 900, "cwd": "/work/app"}, append(events, long), 40)
	p, err := OfflineProject(home, sessA)
	if err != nil || len(p.Bubbles) != 4 {
		t.Fatalf("cut file %+v %v", p, err)
	}
}
