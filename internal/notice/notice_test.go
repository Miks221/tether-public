package notice

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func newStore(t *testing.T) (*Store, *clock, string) {
	t.Helper()
	c := &clock{t: time.Unix(1_800_000_000, 0)}
	path := filepath.Join(t.TempDir(), "notices.json")
	s, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, path
}

func sample(id string) Input {
	return Input{ID: id, Source: "talos", Title: "结局", Body: "正文"}
}

func TestSubmitSameIDDoesNotChange(t *testing.T) {
	s, _, _ := newStore(t)
	var changes []Change
	s.OnChange = func(c Change) { changes = append(changes, c) }
	first, created, err := s.Submit(sample("nt_one"))
	if err != nil || !created || first.State != Unread || first.Title != "结局" {
		t.Fatalf("first: %+v created %v %v", first, created, err)
	}
	second, created, err := s.Submit(Input{ID: "nt_one", Source: "talos", Title: "别的", Body: "别的正文", TTL: 60})
	if err != nil || created || second != first {
		t.Fatalf("same id: %+v created %v %v", second, created, err)
	}
	if len(changes) != 1 || changes[0].State != Unread || changes[0].Unread != 1 || changes[0].Notice.ID != "nt_one" {
		t.Fatalf("changes: %+v", changes)
	}
	if got := s.List(); len(got) != 1 || got[0].Title != "结局" {
		t.Fatalf("list: %+v", got)
	}
}

func TestSubmitValidation(t *testing.T) {
	s, _, _ := newStore(t)
	long := func(n int) string { return strings.Repeat("a", n) }
	bad := []Input{
		{Source: "talos", Title: ""},
		{Source: "talos", Title: "\xff"},
		{Source: "talos", Title: long(maxTitle + 1)},
		{Source: "Talos", Title: "t"},
		{Source: "", Title: "t"},
		{Source: long(maxSource + 1), Title: "t"},
		{Source: ".talos", Title: "t"},
		{ID: " has space", Source: "talos", Title: "t"},
		{ID: long(maxID + 1), Source: "talos", Title: "t"},
		{Source: "talos", Title: "t", Body: "\xff"},
		{Source: "talos", Title: "t", Body: long(maxBody + 1)},
		{Source: "talos", Title: "t", TTL: 59},
		{Source: "talos", Title: "t", TTL: int64(MaxTTL/time.Second) + 1},
		{Source: "talos", Title: "t", TTL: -1},
	}
	for _, in := range bad {
		if _, _, err := s.Submit(in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%+v: %v", in, err)
		}
	}
	if len(s.List()) != 0 {
		t.Fatal("invalid submits were stored")
	}
	ok, created, err := s.Submit(Input{Source: "talos", Title: long(maxTitle), Body: long(maxBody), TTL: int64(MinTTL / time.Second)})
	if err != nil || !created || ok.Expires-ok.Created != MinTTL.Milliseconds() {
		t.Fatalf("min ttl: %+v %v", ok, err)
	}
	week, created, err := s.Submit(Input{ID: "week", Source: "a", Title: "t", TTL: int64(MaxTTL / time.Second)})
	if err != nil || !created || week.Expires-week.Created != MaxTTL.Milliseconds() {
		t.Fatalf("max ttl: %+v %v", week, err)
	}
	def, _, err := s.Submit(Input{ID: "def", Source: "talos", Title: "t"})
	if err != nil || def.Expires-def.Created != DefaultTTL.Milliseconds() {
		t.Fatalf("default ttl: %+v %v", def, err)
	}
}

func TestGeneratedID(t *testing.T) {
	s, _, _ := newStore(t)
	re := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]*$`)
	a, _, err := s.Submit(Input{Source: "talos", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := s.Submit(Input{Source: "talos", Title: "t"})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if !strings.HasPrefix(id, "nt_") || len(id) > maxID || !re.MatchString(id) {
			t.Fatalf("id %q", id)
		}
	}
	if a.ID == b.ID {
		t.Fatal("two generated ids match")
	}
}

func TestCapDropsOldest(t *testing.T) {
	s, c, _ := newStore(t)
	var changes []Change
	s.OnChange = func(ch Change) { changes = append(changes, ch) }
	if _, _, err := s.Submit(sample("z")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < Max-1; i++ {
		c.add(time.Millisecond)
		if _, _, err := s.Submit(sample(fmt.Sprintf("a%03d", i))); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Submit(sample("new")); err != nil {
		t.Fatal(err)
	}
	if len(changes) < 2 {
		t.Fatal(changes)
	}
	gone, added := changes[len(changes)-2], changes[len(changes)-1]
	if gone.State != Gone || gone.Notice.ID != "z" || gone.Unread != Max-1 {
		t.Fatalf("gone: %+v", gone)
	}
	if added.State != Unread || added.Notice.ID != "new" || added.Unread != Max {
		t.Fatalf("added: %+v", added)
	}
	for _, n := range s.List() {
		if n.ID == "z" {
			t.Fatal("oldest kept")
		}
	}
	if len(s.List()) != Max || s.Unread() != Max {
		t.Fatalf("len %d unread %d", len(s.List()), s.Unread())
	}
}

func TestCapTieBreaksByID(t *testing.T) {
	s, _, _ := newStore(t)
	for i := Max - 1; i >= 0; i-- {
		if _, _, err := s.Submit(sample(fmt.Sprintf("n%03d", i))); err != nil {
			t.Fatal(err)
		}
	}
	var last []Change
	s.OnChange = func(ch Change) { last = append(last, ch) }
	if _, _, err := s.Submit(sample("n100")); err != nil {
		t.Fatal(err)
	}
	if len(last) != 2 || last[0].State != Gone || last[0].Notice.ID != "n000" || last[1].Notice.ID != "n100" {
		t.Fatalf("tie: %+v", last)
	}
	ids := map[string]bool{}
	for _, n := range s.List() {
		ids[n.ID] = true
	}
	if ids["n000"] || !ids["n099"] || !ids["n100"] || len(ids) != Max {
		t.Fatalf("ids: n000 %v n099 %v n100 %v len %d", ids["n000"], ids["n099"], ids["n100"], len(ids))
	}
}

func TestReadAndSweep(t *testing.T) {
	s, c, path := newStore(t)
	var changes []Change
	s.OnChange = func(ch Change) { changes = append(changes, ch) }
	if _, _, err := s.Submit(Input{ID: "keep", Source: "talos", Title: "t", Body: "body", TTL: 120}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Submit(Input{ID: "drop", Source: "talos", Title: "t", TTL: 60}); err != nil {
		t.Fatal(err)
	}
	got, changed, err := s.Read("keep")
	if err != nil || !changed || got.State != Read || got.Body != "body" || s.Unread() != 1 {
		t.Fatalf("read: %+v changed %v unread %d %v", got, changed, s.Unread(), err)
	}
	again, changed, err := s.Read("keep")
	if err != nil || changed || again.State != Read {
		t.Fatalf("second read: %+v %v %v", again, changed, err)
	}
	if _, _, err := s.Read("missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing: %v", err)
	}
	c.add(time.Minute)
	s.Sweep()
	if list := s.List(); len(list) != 1 || list[0].ID != "keep" || list[0].State != Read {
		t.Fatalf("after sweep: %+v", list)
	}
	var gone bool
	for _, ch := range changes {
		if ch.State == Gone && ch.Notice.ID == "drop" {
			gone = true
		}
	}
	if !gone {
		t.Fatalf("no gone: %+v", changes)
	}
	c.add(time.Minute)
	s2, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	var restarted []Change
	s2.OnChange = func(ch Change) { restarted = append(restarted, ch) }
	s2.Sweep()
	if len(s2.List()) != 0 || len(restarted) != 1 || restarted[0].State != Gone || restarted[0].Notice.ID != "keep" {
		t.Fatalf("reopen: list %+v changes %+v", s2.List(), restarted)
	}
}

func TestRestartKeepsReadState(t *testing.T) {
	s, _, path := newStore(t)
	if _, _, err := s.Submit(sample("nt_keep")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Read("nt_keep"); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	s2, err := Open(path, time.Now)
	if err != nil {
		t.Fatal(err)
	}
	list := s2.List()
	if len(list) != 1 || list[0].State != Read || list[0].Title != "结局" || list[0].Body != "正文" {
		t.Fatalf("reloaded: %+v", list)
	}
}

func TestStoreTooLarge(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notices.json")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), maxFile+1), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, time.Now)
	if err != nil || s.SetAside != path+".bad" || len(s.List()) != 0 {
		t.Fatalf("oversized store: %v %q", err, s.SetAside)
	}
	if _, err := os.Stat(path + ".bad"); err != nil {
		t.Fatal("not set aside:", err)
	}
}

func TestCorruptStoreSetAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notices.json")
	if err := os.WriteFile(path, []byte(`{"notices":[`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, time.Now)
	if err != nil || s.SetAside == "" {
		t.Fatalf("corrupt store: %v", err)
	}
	if _, _, err := s.Submit(sample("after")); err != nil {
		t.Fatal(err)
	}
}

func TestWorstCaseFitsTheFile(t *testing.T) {
	s, _, path := newStore(t)
	body := strings.Repeat("\x01", maxBody)
	title := strings.Repeat("<", maxTitle)
	for i := 0; i < Max; i++ {
		in := sample(fmt.Sprintf("n%03d", i))
		in.Title, in.Body = title, body
		if _, _, err := s.Submit(in); err != nil {
			t.Fatal(err)
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.Size() > maxFile {
		t.Fatalf("store %d bytes, limit %d: %v", info.Size(), maxFile, err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte(`\u003c`)) {
		t.Fatal("< escaped on disk")
	}
	if s2, err := Open(path, time.Now); err != nil || s2.SetAside != "" || len(s2.List()) != Max {
		t.Fatalf("reopen: %v", err)
	}
}

// A notice may name a conversation of this computer. Both parts or neither;
// they survive a restart, and a file that names one badly loads without it.
// A submit in JSON cannot set them.
func TestConversationLink(t *testing.T) {
	s, _, path := newStore(t)
	in := sample("nt_link")
	in.Host, in.Conversation = "codex", "019a0000-0000-7000-8000-000000000001"
	got, created, err := s.Submit(in)
	if err != nil || !created || got.Host != "codex" || got.Conversation != in.Conversation {
		t.Fatalf("submit: %+v %v %v", got, created, err)
	}
	for _, bad := range [][2]string{{"codex", ""}, {"", "c1"}, {"Codex", "c1"}, {"codex", "c\n1"}, {"codex", "c\u202e1"}, {"codex", "\xff"}, {"codex", strings.Repeat("c", maxConversation+1)}} {
		in := sample("")
		in.Host, in.Conversation = bad[0], bad[1]
		if _, _, err := s.Submit(in); !errors.Is(err, ErrInvalid) {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	var fromJSON Input
	if err := json.Unmarshal([]byte(`{"source":"talos","title":"t","host":"codex","conversation":"c1"}`), &fromJSON); err != nil || fromJSON.Host != "" || fromJSON.Conversation != "" {
		t.Fatalf("a submit in JSON set the conversation: %+v %v", fromJSON, err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	raw = bytes.Replace(raw, []byte(`]}`), []byte(`,{"id":"odd","source":"x","state":"unread","title":"t","created":1,"expires":99999999999999,"host":"codex","conversation":"a\nb"}]}`), 1)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(path, func() time.Time { return time.UnixMilli(2) })
	if err != nil {
		t.Fatal(err)
	}
	by := map[string]Notice{}
	for _, n := range s2.List() {
		by[n.ID] = n
	}
	if n := by["nt_link"]; n.Host != "codex" || n.Conversation != in.Conversation {
		t.Fatalf("reloaded: %+v", n)
	}
	if n, ok := by["odd"]; !ok || n.Host != "" || n.Conversation != "" {
		t.Fatalf("a badly named conversation was kept: %+v (loaded %v)", n, ok)
	}
	plain, _ := json.Marshal(Notice{ID: "p", Source: "talos"})
	if strings.Contains(string(plain), "host") || strings.Contains(string(plain), "conversation") {
		t.Fatalf("a notice about no conversation names one: %s", plain)
	}
}

func TestOpenDropsInvalidAndTrims(t *testing.T) {
	path := filepath.Join(t.TempDir(), "notices.json")
	var b strings.Builder
	b.WriteString(`{"notices":[{"id":"bad id","source":"x","state":"unread"},{"id":"odd","source":"x","state":"later"},{"id":"long","source":"x","state":"read","created":5000,"expires":999999999999999}`)
	for i := 0; i < Max+5; i++ {
		fmt.Fprintf(&b, `,{"id":"k%03d","source":"x","state":"unread","created":%d,"expires":%d}`, i, 1000+i, 1000+i+60_000)
	}
	b.WriteString(`]}`)
	if err := os.WriteFile(path, []byte(b.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path, func() time.Time { return time.UnixMilli(0) })
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, n := range s.List() {
		ids[n.ID] = true
		if n.ID == "long" && n.Expires > 5000+MaxTTL.Milliseconds() {
			t.Fatalf("expiry not clamped: %d", n.Expires)
		}
	}
	if len(ids) != Max || ids["bad id"] || ids["odd"] || !ids["long"] || ids["k005"] || !ids["k006"] {
		t.Fatalf("kept %d, long %v", len(ids), ids["long"])
	}
}

func TestOnChangeDoesNotHoldTheLock(t *testing.T) {
	s, _, _ := newStore(t)
	s.OnChange = func(Change) {
		s.Unread()
		_ = s.List()
	}
	errc := make(chan error, 1)
	go func() {
		_, _, err := s.Submit(sample("nt_lock"))
		errc <- err
	}()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnChange ran while the store lock was held")
	}
}
