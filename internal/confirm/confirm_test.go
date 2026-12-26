package confirm

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	path := filepath.Join(t.TempDir(), "confirms.json")
	s, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	return s, c, path
}

func input(id string) Input {
	return Input{
		ID: id, Source: "dingduty", Title: "张三", Summary: "问进度", Body: "今天能出吗", Draft: "明天给你", Editable: true,
		Choices: []Choice{{ID: "opt:0", Label: "按方案 1 回"}, {ID: "redraft", Label: "重拟", Input: "text"}},
	}
}

func TestSubmitIdempotent(t *testing.T) {
	s, _, _ := newStore(t)
	var added []Change
	s.OnChange = func(c Change) { added = append(added, c) }
	r, created, err := s.Submit(input("dingduty:a1:1"))
	if err != nil || !created || r.State != Pending {
		t.Fatalf("first submit: %+v %v %v", r, created, err)
	}
	in := input("dingduty:a1:1")
	in.Title = "别的标题"
	r2, created, err := s.Submit(in)
	if err != nil || created || r2.Title != "张三" {
		t.Fatalf("second submit must return the first: %+v %v %v", r2, created, err)
	}
	if s.Pending() != 1 || len(added) != 1 || !added[0].Added || added[0].Pending != 1 {
		t.Fatalf("pending %d changes %+v", s.Pending(), added)
	}
}

func TestSubmitValidation(t *testing.T) {
	s, _, _ := newStore(t)
	bad := []func(*Input){
		func(in *Input) { in.ID = "" },
		func(in *Input) { in.ID = "has space" },
		func(in *Input) { in.Source = "Bad" },
		func(in *Input) { in.Title = "" },
		func(in *Input) { in.Draft, in.Editable = "", true },
		func(in *Input) { in.Draft, in.Editable, in.Choices = "", false, nil },
		func(in *Input) { in.Choices = append(in.Choices, Choice{ID: "opt:0", Label: "dup"}) },
		func(in *Input) { in.Choices[0].Input = "file" },
		func(in *Input) { in.ExpiresIn = 30 },
		func(in *Input) { in.ExpiresIn = 2 * 24 * 3600 },
		func(in *Input) { in.Body = string(make([]byte, maxBody+1)) },
		func(in *Input) { in.Title = "\xff" },
		func(in *Input) {
			for i := 0; i < MaxChoices; i++ {
				in.Choices = append(in.Choices, Choice{ID: "c" + string(rune('a'+i)), Label: "x"})
			}
		},
	}
	for i, mutate := range bad {
		in := input("x")
		mutate(&in)
		if _, _, err := s.Submit(in); !errors.Is(err, ErrInvalid) {
			t.Errorf("case %d: want ErrInvalid, got %v", i, err)
		}
	}
}

func TestLongCJKFits(t *testing.T) {
	s, _, _ := newStore(t)
	in := input("cjk")
	cjk := func(n int) string { return strings.Repeat("确", n) }
	in.Title, in.Summary = cjk(60), cjk(80)
	in.Choices = []Choice{{ID: "opt:0:dispatch", Label: cjk(60), Input: "text", Hint: cjk(10)}}
	if _, _, err := s.Submit(in); err != nil {
		t.Fatalf("60-character titles and labels must fit: %v", err)
	}
}

func TestPendingLimit(t *testing.T) {
	s, _, _ := newStore(t)
	for i := 0; i < MaxPending; i++ {
		if _, _, err := s.Submit(input("r" + string(rune('A'+i%26)) + string(rune('a'+i/26)))); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := s.Submit(input("one-more")); !errors.Is(err, ErrFull) {
		t.Fatalf("want ErrFull, got %v", err)
	}
}

func TestAnswerOnceAndStates(t *testing.T) {
	s, _, _ := newStore(t)
	for _, id := range []string{"a", "b", "c", "d", "e"} {
		if _, _, err := s.Submit(input(id)); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		id    string
		a     Answer
		state string
	}{
		{"a", Answer{Result: ResultApprove, Device: "dev1"}, Approved},
		{"b", Answer{Result: ResultApprove, Text: "后天给你"}, Edited},
		{"c", Answer{Result: ResultApprove, Text: "明天给你"}, Approved},
		{"d", Answer{Result: ResultReject, Text: "ignored"}, Rejected},
		{"e", Answer{Result: ResultChoose, Choice: "redraft", Text: "短一点"}, Chosen},
	}
	for _, c := range cases {
		r, err := s.Answer(c.id, c.a)
		if err != nil || r.State != c.state {
			t.Fatalf("%s: %+v %v", c.id, r, err)
		}
	}
	r, _ := s.Get("d")
	if r.Answer.Text != "" {
		t.Fatalf("reject keeps no text: %+v", r.Answer)
	}
	r, err := s.Answer("a", Answer{Result: ResultReject, Device: "dev2"})
	if !errors.Is(err, ErrSettled) || r.State != Approved || r.Answer.Device != "dev1" {
		t.Fatalf("second answer must lose: %+v %v", r, err)
	}
}

func TestBadAnswers(t *testing.T) {
	s, _, _ := newStore(t)
	in := input("a")
	in.Editable = false
	if _, _, err := s.Submit(in); err != nil {
		t.Fatal(err)
	}
	for i, a := range []Answer{
		{Result: ResultApprove, Text: "改了"},       // not editable
		{Result: ResultChoose, Choice: "opt:9"},   // unknown choice
		{Result: ResultChoose, Choice: "redraft"}, // needs text
		{Result: "maybe"},                         // unknown result
	} {
		if _, err := s.Answer("a", a); !errors.Is(err, ErrAnswer) {
			t.Errorf("case %d: want ErrAnswer, got %v", i, err)
		}
	}
	if r, _ := s.Get("a"); r.State != Pending {
		t.Fatalf("bad answers must not settle: %s", r.State)
	}
	if _, err := s.Answer("nope", Answer{Result: ResultReject}); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
}

func TestExpireAndWithdraw(t *testing.T) {
	s, c, _ := newStore(t)
	var changes []Change
	s.OnChange = func(ch Change) { changes = append(changes, ch) }
	if _, _, err := s.Submit(input("a")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Submit(input("b")); err != nil {
		t.Fatal(err)
	}
	c.add(DefaultExpiresIn)
	r, err := s.Get("a")
	if err != nil || r.State != Expired {
		t.Fatalf("want expired: %+v %v", r, err)
	}
	if _, err := s.Answer("b", Answer{Result: ResultApprove}); !errors.Is(err, ErrSettled) {
		t.Fatalf("expired requests cannot be answered: %v", err)
	}
	if r, err := s.Withdraw("b"); err != nil || r.State != Expired {
		t.Fatalf("withdraw of a settled request reports it: %+v %v", r, err)
	}
	expired := 0
	for _, ch := range changes {
		if ch.Request.State == Expired {
			expired++
		}
	}
	if expired != 2 {
		t.Fatalf("both expiries reported once: %+v", changes)
	}
	if _, _, err := s.Submit(input("c")); err != nil {
		t.Fatal(err)
	}
	if r, err := s.Withdraw("c"); err != nil || r.State != Withdrawn {
		t.Fatalf("withdraw: %+v %v", r, err)
	}
}

func TestRestartKeepsPendingAndPrunes(t *testing.T) {
	s, c, path := newStore(t)
	if _, _, err := s.Submit(input("keep")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Submit(input("done")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Answer("done", Answer{Result: ResultReject}); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("store mode: %v %v", info.Mode(), err)
		}
	}
	again, err := Open(path, c.now)
	if err != nil {
		t.Fatal(err)
	}
	r, err := again.Get("keep")
	if err != nil || r.State != Pending || r.Expires != r.Created+DefaultExpiresIn.Milliseconds() {
		t.Fatalf("pending survives restart: %+v %v", r, err)
	}
	if list := again.List(); len(list) != 2 || list[0].ID != "keep" {
		t.Fatalf("list: %+v", list)
	}
	c.add(Keep + time.Hour)
	again.Sweep()
	if _, err := again.Get("done"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old receipt pruned: %v", err)
	}
}

func TestWaitWakesOnSettle(t *testing.T) {
	s, _, _ := newStore(t)
	if _, _, err := s.Submit(input("a")); err != nil {
		t.Fatal(err)
	}
	done := make(chan Request, 1)
	go func() {
		r, _ := s.Wait(context.Background(), "a", 10*time.Second)
		done <- r
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := s.Answer("a", Answer{Result: ResultApprove}); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.State != Approved {
			t.Fatalf("wait returned %s", r.State)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("wait did not wake")
	}
	r, err := s.Wait(context.Background(), "a", time.Second)
	if err != nil || r.State != Approved {
		t.Fatalf("settled returns at once: %+v %v", r, err)
	}
}

func TestBriefHasNoContent(t *testing.T) {
	r := Request{ID: "a", Source: "dingduty", Title: "T", Summary: "S", Body: "B", Draft: "D", State: Pending}
	b := r.Brief()
	if b != (Brief{ID: "a", Source: "dingduty", State: Pending}) {
		t.Fatalf("brief: %+v", b)
	}
}
