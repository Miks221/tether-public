// Package confirm keeps the confirmation requests a local program hands the
// node (confirm.submit) until an authorised device answers them, they expire
// or the program withdraws them. A request is settled exactly once; anything
// but approved, edited or chosen means "do not act". Pending requests survive
// a restart in a 0600 file; settled ones stay seven days as receipts.
//
// The package holds titles, summaries and bodies but never logs them; callers
// must not either.
package confirm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// States. Pending is the only open one.
const (
	Pending   = "pending"
	Approved  = "approved"  // approved as shown
	Edited    = "edited"    // approved with the device's text instead of the draft
	Rejected  = "rejected"  // refused
	Chosen    = "chosen"    // one of the request's own choices
	Expired   = "expired"   // nobody answered in time
	Withdrawn = "withdrawn" // the submitting program took it back
)

// Answer results a device may give.
const (
	ResultApprove = "approve"
	ResultReject  = "reject"
	ResultChoose  = "choose"
)

// Limits.
const (
	MaxPending       = 50
	DefaultExpiresIn = 30 * time.Minute
	MinExpiresIn     = time.Minute
	MaxExpiresIn     = 24 * time.Hour
	Keep             = 7 * 24 * time.Hour
	MaxChoices       = 8
	maxID            = 128
	maxSource        = 32
	maxTitle         = 360 // bytes: about 120 CJK characters
	maxSummary       = 600
	maxBody          = 64 << 10
	maxDraft         = 64 << 10
	maxText          = 64 << 10
	maxLabel         = 240
	maxHint          = 120
	maxChoiceID      = 32
	maxFile          = 8 << 20
)

var (
	idPattern       = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9:._-]*$`)
	sourcePattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
	choiceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)
)

// Errors.
var (
	ErrNotFound = errors.New("confirm: no such request")
	ErrSettled  = errors.New("confirm: request already settled")
	ErrFull     = errors.New("confirm: too many pending requests")
	ErrInvalid  = errors.New("confirm: invalid request")
	ErrAnswer   = errors.New("confirm: invalid answer")
)

// Choice is one extra option of a request. Input "text" means the device
// must send text with it (a plan, a note).
type Choice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Input string `json:"input,omitempty"`
	Hint  string `json:"hint,omitempty"`
}

// Input is what confirm.submit takes.
type Input struct {
	ID        string   `json:"id"`
	Source    string   `json:"source"`
	Title     string   `json:"title"`
	Summary   string   `json:"summary"`
	Body      string   `json:"body"`
	Draft     string   `json:"draft"`    // the text "approve" stands for; empty = no plain approve
	Editable  bool     `json:"editable"` // the device may approve with its own text instead of Draft
	Choices   []Choice `json:"choices"`
	ExpiresIn int64    `json:"expires_in"` // seconds; 0 = DefaultExpiresIn
}

// Answer is how a request was settled by a device.
type Answer struct {
	Result string `json:"result"`
	Choice string `json:"choice,omitempty"`
	Text   string `json:"text,omitempty"`
	Device string `json:"device,omitempty"`
	At     int64  `json:"at"` // unix ms
}

// Request is one confirmation request.
type Request struct {
	ID       string   `json:"id"`
	Source   string   `json:"source"`
	Title    string   `json:"title"`
	Summary  string   `json:"summary"`
	Body     string   `json:"body"`
	Draft    string   `json:"draft"`
	Editable bool     `json:"editable"`
	Choices  []Choice `json:"choices"`
	Created  int64    `json:"created"` // unix ms
	Expires  int64    `json:"expires"` // unix ms
	State    string   `json:"state"`
	Settled  int64    `json:"settled,omitempty"` // unix ms
	Answer   *Answer  `json:"answer,omitempty"`
}

// Brief is a request without its title, summary, body or draft: what events
// and logs may carry.
type Brief struct {
	ID     string `json:"id"`
	Source string `json:"source"`
	State  string `json:"state"`
}

// Brief returns the content-free view.
func (r Request) Brief() Brief { return Brief{ID: r.ID, Source: r.Source, State: r.State} }

// Change is reported to OnChange after a request was added or settled.
type Change struct {
	Request Request
	Pending int // pending requests after the change
	Added   bool
}

// Store holds the requests.
type Store struct {
	path string
	now  func() time.Time

	mu      sync.Mutex
	reqs    map[string]*Request
	waiters map[string][]chan struct{}

	// OnChange runs after each add or settlement, outside the lock.
	OnChange func(Change)
}

// Open loads path (a missing file is an empty store).
func Open(path string, now func() time.Time) (*Store, error) {
	if now == nil {
		now = time.Now
	}
	s := &Store{path: path, now: now, reqs: map[string]*Request{}, waiters: map[string][]chan struct{}{}}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, fmt.Errorf("confirm: stat store: %w", err)
	}
	if info.Size() > maxFile {
		return nil, fmt.Errorf("confirm: store larger than %d bytes", maxFile)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("confirm: read store: %w", err)
	}
	var file struct {
		Requests []*Request `json:"requests"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("confirm: parse store: %w", err)
	}
	for _, r := range file.Requests {
		if r != nil && r.ID != "" {
			s.reqs[r.ID] = r
		}
	}
	return s, nil
}

func (s *Store) ms() int64 { return s.now().UnixMilli() }

func checkLen(field, v string, max int) error {
	if !utf8.ValidString(v) {
		return fmt.Errorf("%w: %s is not UTF-8", ErrInvalid, field)
	}
	if len(v) > max {
		return fmt.Errorf("%w: %s longer than %d bytes", ErrInvalid, field, max)
	}
	return nil
}

func (in Input) check() error {
	if len(in.ID) > maxID || !idPattern.MatchString(in.ID) {
		return fmt.Errorf("%w: id", ErrInvalid)
	}
	if len(in.Source) > maxSource || !sourcePattern.MatchString(in.Source) {
		return fmt.Errorf("%w: source", ErrInvalid)
	}
	for _, f := range []struct {
		name, v string
		max     int
	}{{"title", in.Title, maxTitle}, {"summary", in.Summary, maxSummary}, {"body", in.Body, maxBody}, {"draft", in.Draft, maxDraft}} {
		if err := checkLen(f.name, f.v, f.max); err != nil {
			return err
		}
	}
	if in.Title == "" {
		return fmt.Errorf("%w: title is empty", ErrInvalid)
	}
	if in.Editable && in.Draft == "" {
		return fmt.Errorf("%w: editable needs a draft", ErrInvalid)
	}
	if len(in.Choices) > MaxChoices {
		return fmt.Errorf("%w: more than %d choices", ErrInvalid, MaxChoices)
	}
	if in.Draft == "" && len(in.Choices) == 0 {
		return fmt.Errorf("%w: nothing to approve", ErrInvalid)
	}
	seen := map[string]bool{}
	for _, c := range in.Choices {
		if len(c.ID) > maxChoiceID || !choiceIDPattern.MatchString(c.ID) || seen[c.ID] {
			return fmt.Errorf("%w: choice id", ErrInvalid)
		}
		seen[c.ID] = true
		if c.Label == "" {
			return fmt.Errorf("%w: choice label is empty", ErrInvalid)
		}
		if err := checkLen("choice label", c.Label, maxLabel); err != nil {
			return err
		}
		if err := checkLen("choice hint", c.Hint, maxHint); err != nil {
			return err
		}
		if c.Input != "" && c.Input != "text" {
			return fmt.Errorf("%w: choice input", ErrInvalid)
		}
	}
	exp := time.Duration(in.ExpiresIn) * time.Second
	if in.ExpiresIn != 0 && (exp < MinExpiresIn || exp > MaxExpiresIn) {
		return fmt.Errorf("%w: expires_in must be between %d and %d seconds", ErrInvalid, int(MinExpiresIn.Seconds()), int(MaxExpiresIn.Seconds()))
	}
	return nil
}

// Submit adds a request. The same id again returns the existing request
// (created false) whatever the input says.
func (s *Store) Submit(in Input) (Request, bool, error) {
	if err := in.check(); err != nil {
		return Request{}, false, err
	}
	s.mu.Lock()
	s.sweepLocked()
	if r, ok := s.reqs[in.ID]; ok {
		out := *r
		s.mu.Unlock()
		return out, false, nil
	}
	if s.pendingLocked() >= MaxPending {
		s.mu.Unlock()
		return Request{}, false, ErrFull
	}
	exp := DefaultExpiresIn
	if in.ExpiresIn != 0 {
		exp = time.Duration(in.ExpiresIn) * time.Second
	}
	now := s.ms()
	r := &Request{
		ID: in.ID, Source: in.Source, Title: in.Title, Summary: in.Summary, Body: in.Body, Draft: in.Draft,
		Editable: in.Editable, Choices: append([]Choice{}, in.Choices...), Created: now, Expires: now + exp.Milliseconds(), State: Pending,
	}
	if r.Choices == nil {
		r.Choices = []Choice{}
	}
	s.reqs[r.ID] = r
	if err := s.saveLocked(); err != nil {
		delete(s.reqs, r.ID)
		s.mu.Unlock()
		return Request{}, false, err
	}
	out, pending := *r, s.pendingLocked()
	s.mu.Unlock()
	s.report(Change{Request: out, Pending: pending, Added: true})
	return out, true, nil
}

// Get returns a request, expiring it first when its time is up.
func (s *Store) Get(id string) (Request, error) {
	s.mu.Lock()
	changes := s.sweepLocked()
	r, ok := s.reqs[id]
	var out Request
	if ok {
		out = *r
	}
	s.mu.Unlock()
	s.reportAll(changes)
	if !ok {
		return Request{}, ErrNotFound
	}
	return out, nil
}

// Wait returns the request once it is settled, or as it is when d passes or
// ctx ends.
func (s *Store) Wait(ctx context.Context, id string, d time.Duration) (Request, error) {
	s.mu.Lock()
	changes := s.sweepLocked()
	r, ok := s.reqs[id]
	if !ok || r.State != Pending || d <= 0 {
		var out Request
		if ok {
			out = *r
		}
		s.mu.Unlock()
		s.reportAll(changes)
		if !ok {
			return Request{}, ErrNotFound
		}
		return out, nil
	}
	until := time.Duration(r.Expires-s.ms())*time.Millisecond + 50*time.Millisecond
	if until < d {
		d = until
	}
	ch := make(chan struct{})
	s.waiters[id] = append(s.waiters[id], ch) // registered under the same lock that saw it pending
	s.mu.Unlock()
	s.reportAll(changes)
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ch:
	case <-t.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	list := s.waiters[id]
	for i, w := range list {
		if w == ch {
			s.waiters[id] = append(list[:i], list[i+1:]...)
			break
		}
	}
	if len(s.waiters[id]) == 0 {
		delete(s.waiters, id)
	}
	s.mu.Unlock()
	return s.Get(id)
}

// Answer settles a pending request for device. A request settled before
// returns ErrSettled together with its current state.
func (s *Store) Answer(id string, a Answer) (Request, error) {
	if err := checkLen("text", a.Text, maxText); err != nil {
		return Request{}, fmt.Errorf("%w: %v", ErrAnswer, err)
	}
	s.mu.Lock()
	changes := s.sweepLocked()
	r, ok := s.reqs[id]
	if !ok {
		s.mu.Unlock()
		s.reportAll(changes)
		return Request{}, ErrNotFound
	}
	if r.State != Pending {
		out := *r
		s.mu.Unlock()
		s.reportAll(changes)
		return out, ErrSettled
	}
	state, err := r.judge(&a)
	if err != nil {
		s.mu.Unlock()
		s.reportAll(changes)
		return Request{}, err
	}
	a.At = s.ms()
	prev := *r
	r.State, r.Settled, r.Answer = state, a.At, &a
	if err := s.saveLocked(); err != nil {
		*r = prev
		s.mu.Unlock()
		s.reportAll(changes)
		return Request{}, err
	}
	out, pending := *r, s.pendingLocked()
	s.wakeLocked(id)
	s.mu.Unlock()
	s.reportAll(changes)
	s.report(Change{Request: out, Pending: pending})
	return out, nil
}

func (r *Request) judge(a *Answer) (string, error) {
	switch a.Result {
	case ResultApprove:
		if r.Draft == "" {
			return "", fmt.Errorf("%w: nothing to approve", ErrAnswer)
		}
		a.Choice = ""
		if a.Text == "" || a.Text == r.Draft {
			a.Text = ""
			return Approved, nil
		}
		if !r.Editable {
			return "", fmt.Errorf("%w: this request takes no edits", ErrAnswer)
		}
		return Edited, nil
	case ResultReject:
		a.Choice, a.Text = "", ""
		return Rejected, nil
	case ResultChoose:
		for _, c := range r.Choices {
			if c.ID != a.Choice {
				continue
			}
			if c.Input == "text" && a.Text == "" {
				return "", fmt.Errorf("%w: choice %s needs text", ErrAnswer, c.ID)
			}
			if c.Input == "" {
				a.Text = ""
			}
			return Chosen, nil
		}
		return "", fmt.Errorf("%w: no such choice", ErrAnswer)
	}
	return "", fmt.Errorf("%w: result", ErrAnswer)
}

// Withdraw settles a pending request as withdrawn; a settled one is returned
// as it is (no error), so the caller can see how it ended.
func (s *Store) Withdraw(id string) (Request, error) {
	s.mu.Lock()
	changes := s.sweepLocked()
	r, ok := s.reqs[id]
	if !ok {
		s.mu.Unlock()
		s.reportAll(changes)
		return Request{}, ErrNotFound
	}
	if r.State != Pending {
		out := *r
		s.mu.Unlock()
		s.reportAll(changes)
		return out, nil
	}
	prev := *r
	r.State, r.Settled = Withdrawn, s.ms()
	if err := s.saveLocked(); err != nil {
		*r = prev
		s.mu.Unlock()
		s.reportAll(changes)
		return Request{}, err
	}
	out, pending := *r, s.pendingLocked()
	s.wakeLocked(id)
	s.mu.Unlock()
	s.reportAll(changes)
	s.report(Change{Request: out, Pending: pending})
	return out, nil
}

// List returns pending requests (oldest first) followed by those settled in
// the last day (newest first).
func (s *Store) List() []Request {
	s.mu.Lock()
	changes := s.sweepLocked()
	day := s.ms() - (24 * time.Hour).Milliseconds()
	var open, done []Request
	for _, r := range s.reqs {
		switch {
		case r.State == Pending:
			open = append(open, *r)
		case r.Settled >= day:
			done = append(done, *r)
		}
	}
	s.mu.Unlock()
	s.reportAll(changes)
	sort.Slice(open, func(i, j int) bool { return open[i].Created < open[j].Created })
	sort.Slice(done, func(i, j int) bool { return done[i].Settled > done[j].Settled })
	return append(open, done...)
}

// Pending counts open requests.
func (s *Store) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pendingLocked()
}

// Sweep expires what is due and drops receipts older than Keep.
func (s *Store) Sweep() {
	s.mu.Lock()
	changes := s.sweepLocked()
	s.mu.Unlock()
	s.reportAll(changes)
}

func (s *Store) pendingLocked() int {
	n := 0
	for _, r := range s.reqs {
		if r.State == Pending {
			n++
		}
	}
	return n
}

// sweepLocked expires due requests and prunes old receipts, saving when
// anything changed; the returned changes are reported after unlocking.
func (s *Store) sweepLocked() []Change {
	now := s.ms()
	var expired []*Request
	dirty := false
	for id, r := range s.reqs {
		if r.State == Pending && now >= r.Expires {
			r.State, r.Settled = Expired, now
			expired = append(expired, r)
			s.wakeLocked(id)
			dirty = true
			continue
		}
		if r.State != Pending && now-r.Settled > Keep.Milliseconds() {
			delete(s.reqs, id)
			dirty = true
		}
	}
	if dirty {
		_ = s.saveLocked() // retried on the next change; the in-memory state is authoritative
	}
	if len(expired) == 0 {
		return nil
	}
	pending := s.pendingLocked()
	out := make([]Change, 0, len(expired))
	for _, r := range expired {
		out = append(out, Change{Request: *r, Pending: pending})
	}
	return out
}

func (s *Store) wakeLocked(id string) {
	for _, ch := range s.waiters[id] {
		close(ch)
	}
	delete(s.waiters, id)
}

func (s *Store) saveLocked() error {
	if s.path == "" {
		return nil
	}
	list := make([]*Request, 0, len(s.reqs))
	for _, r := range s.reqs {
		list = append(list, r)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].Created < list[j].Created })
	raw, err := json.Marshal(struct {
		Requests []*Request `json:"requests"`
	}{list})
	if err != nil {
		return fmt.Errorf("confirm: encode store: %w", err)
	}
	if err := fsutil.WriteFileAtomic(s.path, raw, 0o600); err != nil {
		return fmt.Errorf("confirm: save store: %w", err)
	}
	return nil
}

func (s *Store) report(c Change) {
	if s.OnChange != nil {
		s.OnChange(c)
	}
}

func (s *Store) reportAll(cs []Change) {
	for _, c := range cs {
		s.report(c)
	}
}
