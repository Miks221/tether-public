package web

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestPWACacheKeepsTheLastListAndThread(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS cache checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "cache.mjs"))
	store, _ := filepath.Abs(filepath.Join("app", "store.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, script, store)
	out, err := cmd.Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node cache.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		ListLen       int            `json:"listLen"`
		ListFirst     map[string]any `json:"listFirst"`
		ListHasExtra  bool           `json:"listHasExtra"`
		RefusedBadID  int            `json:"refusedBadId"`
		Thread        map[string]any `json:"thread"`
		KeptCount     int            `json:"keptCount"`
		KeptHasC1     bool           `json:"keptHasC1"`
		KeptHasOldest bool           `json:"keptHasOldest"`
		AfterDrop     map[string]any `json:"afterDrop"`
		AfterClear    map[string]any `json:"afterClear"`
		Away          struct {
			Asking          []bool  `json:"asking"`
			AskingKeys      []bool  `json:"askingKeys"`
			ListAt          float64 `json:"listAt"`
			ListAtTouched   float64 `json:"listAtTouched"`
			ListAtNotBack   float64 `json:"listAtNotBack"`
			ListAtNeverKept float64 `json:"listAtNeverKept"`
			KiroSectionMade bool    `json:"kiroSectionMade"`
			ListAtPerHost   []int   `json:"listAtPerHost"`
			Thread          struct {
				Generating bool     `json:"generating"`
				SyncedAt   float64  `json:"syncedAt"`
				QueueCount int      `json:"queueCount"`
				QueueItems int      `json:"queueItems"`
				PreviewLen int      `json:"previewLen"`
				ItemKeys   []string `json:"itemKeys"`
				FirstModel string   `json:"firstModel"`
				FirstID    string   `json:"firstId"`
			} `json:"thread"`
			PlainKeys   []string       `json:"plainKeys"`
			Status      map[string]any `json:"status"`
			StatusOther any            `json:"statusOther"`
			StatusKept  float64        `json:"statusKeptAt"`
			AfterStatus []any          `json:"afterStatus"`
		} `json:"away"`
		Doing struct {
			Rows     []map[string]any          `json:"rows"`
			Hosts    map[string]map[string]int `json:"hosts"`
			NoHosts  bool                      `json:"noHosts"`
			Junk     []any                     `json:"junk"`
			KeptJunk bool                      `json:"keptJunk"`
		} `json:"doing"`
		HostQueue struct {
			Hosts  []any `json:"hosts"`
			Cursor any   `json:"cursor"`
			Read   any   `json:"read"`
		} `json:"hostQueue"`
		Old struct {
			Threw any `json:"threw"`
			Read  struct {
				ListAt     float64 `json:"listAt"`
				KiroListAt float64 `json:"kiroListAt"`
				Status     any     `json:"status"`
				Asking     bool    `json:"asking"`
				Generating bool    `json:"generating"`
				Queue      any     `json:"queue"`
				SyncedAt   float64 `json:"syncedAt"`
				Bubbles    int     `json:"bubbles"`
			} `json:"read"`
			After struct {
				OldThread   string  `json:"oldThread"`
				NewSyncedAt float64 `json:"newSyncedAt"`
				ListAt      float64 `json:"listAt"`
				StatusAt    float64 `json:"statusAt"`
				Rows        int     `json:"rows"`
			} `json:"after"`
		} `json:"old"`
		Drafts struct {
			Apart              []string       `json:"apart"`
			Emptied            string         `json:"emptied"`
			TooLong            string         `json:"tooLong"`
			AtLimit            int            `json:"atLimit"`
			Count              int            `json:"count"`
			NewestKept         string         `json:"newestKept"`
			OldestGone         bool           `json:"oldestGone"`
			AfterDrop          []string       `json:"afterDrop"`
			KeyGoneWhenEmpty   any            `json:"keyGoneWhenEmpty"`
			AfterClear         map[string]any `json:"afterClear"`
			FullThrew          bool           `json:"fullThrew"`
			Damaged            []string       `json:"damaged"`
			DamagedThenWritten string         `json:"damagedThenWritten"`
		} `json:"drafts"`
		Opened struct {
			FirstPrimed      bool           `json:"firstPrimed"`
			FirstOpenedCount int            `json:"firstOpenedCount"`
			FirstKinds       []string       `json:"firstKinds"`
			UnprimedKind     string         `json:"unprimedKind"`
			AfterChange      map[string]any `json:"afterChange"`
			AfterOpen        map[string]any `json:"afterOpen"`
			AfterAgain       map[string]any `json:"afterAgain"`
			Count            int            `json:"count"`
			NewestKept       bool           `json:"newestKept"`
			OldestGone       bool           `json:"oldestGone"`
			AfterDrop        []any          `json:"afterDrop"`
			KeyGoneWhenEmpty any            `json:"keyGoneWhenEmpty"`
			AfterClear       map[string]any `json:"afterClear"`
			Kinds            map[string]any `json:"kinds"`
			KeptUnread       []any          `json:"keptUnread"`
		} `json:"opened"`
		Limits struct {
			Queue, Preview, Drafts, Draft, Opened, Restored int
		} `json:"limits"`
		Restored struct {
			First          bool           `json:"first"`
			Replay         bool           `json:"replay"`
			Older          bool           `json:"older"`
			SameSumNewer   bool           `json:"sameSumNewer"`
			MatchHeld      bool           `json:"matchHeld"`
			MatchOther     bool           `json:"matchOther"`
			Different      bool           `json:"different"`
			MatchAfter     bool           `json:"matchAfter"`
			Shape          bool           `json:"shape"`
			Keys           []string       `json:"keys"`
			MatchAfterSent bool           `json:"matchAfterSent"`
			AfterSentSame  bool           `json:"afterSentSame"`
			AfterSentOlder bool           `json:"afterSentOlder"`
			BadID          bool           `json:"badId"`
			EmptyConv      bool           `json:"emptyConv"`
			BadWrote       bool           `json:"badWrote"`
			EmptyWrote     bool           `json:"emptyWrote"`
			OtherNode      bool           `json:"otherNode"`
			Count          int            `json:"count"`
			OldestGone     bool           `json:"oldestGone"`
			AfterDrop      []any          `json:"afterDrop"`
			AfterClear     map[string]any `json:"afterClear"`
			FullThrew      bool           `json:"fullThrew"`
		} `json:"restored"`
		Held struct {
			ReadBeforeFlush     []string       `json:"readBeforeFlush"`
			StoredBeforeFlush   any            `json:"storedBeforeFlush"`
			StoredAfterFlush    []string       `json:"storedAfterFlush"`
			ReadAfterOtherWrite []string       `json:"readAfterOtherWrite"`
			AfterClearAndWait   map[string]any `json:"afterClearAndWait"`
		} `json:"held"`
		AskCache struct {
			Hist     map[string]any `json:"hist"`
			Skip     map[string]any `json:"skip"`
			DraftKey bool           `json:"draftKey"`
		} `json:"askCache"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("output %s: %v", out, err)
	}
	if got.ListLen != 50 || got.ListHasExtra || got.RefusedBadID != 0 {
		t.Fatalf("list: %+v", got)
	}
	if got.ListFirst["id"] != "c-0" || got.ListFirst["title"] != "t0" {
		t.Fatalf("list first %+v", got.ListFirst)
	}
	bubbles, _ := got.Thread["bubbles"].([]any)
	if got.Thread["title"] != "alpha-again" || got.Thread["lastRow"] != 9.0 || got.Thread["updatedAt"] != 1700000000.0 || len(bubbles) != 1 {
		t.Fatalf("thread %+v", got.Thread)
	}
	if !got.KeptHasC1 || got.KeptHasOldest || got.KeptCount != 20 {
		t.Fatalf("thread cap: kept %d c1=%v old0=%v", got.KeptCount, got.KeptHasC1, got.KeptHasOldest)
	}
	if got.AfterDrop["cache"] != nil || got.AfterDrop["v2"] != nil {
		t.Fatalf("drop left %v", got.AfterDrop)
	}
	if len(got.AfterClear) != 0 {
		t.Fatalf("clear left %v", got.AfterClear)
	}

	// what the page shows while the node is away
	a := got.Away
	if !reflect.DeepEqual(a.Asking, []bool{true, false, false}) || !reflect.DeepEqual(a.AskingKeys, []bool{true, false, false}) {
		t.Fatalf("asking rows: %v, key kept %v; only a row that asks carries it", a.Asking, a.AskingKeys)
	}
	if a.ListAt != 5000 || a.ListAtTouched != 6000 || a.ListAtNotBack != 6000 || a.ListAtNeverKept != 0 || a.KiroSectionMade {
		t.Fatalf("list times: %v, touched %v, after an older touch %v, a list never kept %v (section made %v)", a.ListAt, a.ListAtTouched, a.ListAtNotBack, a.ListAtNeverKept, a.KiroSectionMade)
	}
	if !reflect.DeepEqual(a.ListAtPerHost, []int{6000, 7000, 0, 0}) {
		t.Fatalf("list times per host and node: %v", a.ListAtPerHost)
	}
	th := a.Thread
	if !th.Generating || th.SyncedAt != 7000 || th.QueueCount != 25 || th.QueueItems != got.Limits.Queue || th.PreviewLen != got.Limits.Preview || th.FirstModel != "gpt-x" || th.FirstID != "q0" {
		t.Fatalf("thread state: %+v (limits %+v)", th, got.Limits)
	}
	if !reflect.DeepEqual(th.ItemKeys, []string{"id", "model", "preview"}) {
		t.Fatalf("a kept queue item holds %v", th.ItemKeys)
	}
	if got.Limits.Queue != 20 || got.Limits.Preview != 200 {
		t.Fatalf("queue limits %+v", got.Limits)
	}
	// a thread that says none of it keeps the five fields it always had
	if !reflect.DeepEqual(a.PlainKeys, []string{"bubbles", "lastRow", "nextBefore", "title", "updatedAt"}) {
		t.Fatalf("a plain thread holds %v", a.PlainKeys)
	}
	wantStatus := map[string]any{"at": 8000.0, "running": true, "bridge_connected": false, "generating": true, "version": "3.23.12", "adapter": map[string]any{"version": "3.23.12", "patched": true, "verified": false}}
	if !reflect.DeepEqual(a.Status, wantStatus) || a.StatusOther != nil || a.StatusKept != 8000 {
		t.Fatalf("status %v (another node %v, after a bad write %v)", a.Status, a.StatusOther, a.StatusKept)
	}
	if !reflect.DeepEqual(a.AfterStatus, []any{3.0, 1.0, true}) {
		t.Fatalf("a status write cost the lists or the thread: %v", a.AfterStatus)
	}

	// a list row keeps what it was doing, clipped; the status keeps the node's counts of each host, well-formed
	dg := got.Doing
	wantRows := []map[string]any{{"kind": "tool", "name": strings.Repeat("n", 64), "summary": strings.Repeat("s", 200)}, {"kind": "thinking"}, nil, nil}
	if !reflect.DeepEqual(dg.Rows, wantRows) {
		t.Fatalf("rows keep %v", dg.Rows)
	}
	wantCounts := map[string]map[string]int{"cursor": {"generating": 0, "asking": 0}, "codex": {"generating": 2, "asking": 0}, "kiro": {"generating": 0, "asking": 1}, "dsh": {"generating": 0, "asking": 0}, "antigravity": {"generating": 0, "asking": 0}, "claude": {"generating": 0, "asking": 0}}
	if !reflect.DeepEqual(dg.Hosts, wantCounts) || dg.NoHosts || !reflect.DeepEqual(dg.Junk, []any{nil, nil, nil}) || dg.KeptJunk {
		t.Fatalf("hosts kept %v; a status without them keeps none %v; junk %v, kept junk read %v", dg.Hosts, dg.NoHosts, dg.Junk, dg.KeptJunk)
	}

	// another host's queue is kept in its own section, with the same caps
	hq := got.HostQueue
	var wantHosts []any
	for _, host := range []string{"codex", "kiro", "dsh"} {
		wantHosts = append(wantHosts, fmt.Sprintf("25|%d|%s-q0|%d|gpt-x|id,model,preview", got.Limits.Queue, host, got.Limits.Preview))
	}
	if !reflect.DeepEqual(hq.Hosts, wantHosts) || hq.Cursor != "2|2|cursor-q0|200|gpt-x|id,model,preview" || hq.Read != "dsh-q1" {
		t.Fatalf("queues per host: %v, Cursor's %v, read back %v", hq.Hosts, hq.Cursor, hq.Read)
	}

	// a cache from before these fields existed
	o := got.Old
	if o.Threw != false {
		t.Fatalf("an old cache entry made the store throw: %v", o.Threw)
	}
	if o.Read.ListAt != 0 || o.Read.KiroListAt != 0 || o.Read.Status != nil || o.Read.Asking || o.Read.Generating || o.Read.Queue != nil || o.Read.SyncedAt != 0 || o.Read.Bubbles != 1 {
		t.Fatalf("an old cache entry reads as %+v", o.Read)
	}
	if o.After.OldThread != "old" || o.After.NewSyncedAt != 4000 || o.After.ListAt != 0 || o.After.StatusAt != 4000 || o.After.Rows != 1 {
		t.Fatalf("writing to an old cache entry: %+v", o.After)
	}

	// drafts
	d := got.Drafts
	if !reflect.DeepEqual(d.Apart, []string{"cursor draft", "codex draft", "other node draft", "", "", ""}) {
		t.Fatalf("drafts per node, host and conversation: %q", d.Apart)
	}
	if d.Emptied != "" || d.TooLong != "" || d.AtLimit != got.Limits.Draft {
		t.Fatalf("emptied %q, too long %q, at the limit %d characters", d.Emptied, d.TooLong, d.AtLimit)
	}
	if d.Count != got.Limits.Drafts || d.NewestKept != "draft 34" || !d.OldestGone {
		t.Fatalf("draft cap: %d kept (limit %d), newest %q, oldest gone %v", d.Count, got.Limits.Drafts, d.NewestKept, d.OldestGone)
	}
	if !reflect.DeepEqual(d.AfterDrop, []string{"", "other again"}) || d.KeyGoneWhenEmpty != nil || len(d.AfterClear) != 0 {
		t.Fatalf("drafts go with the node %q, the key with the last of them %v, and with the device %v", d.AfterDrop, d.KeyGoneWhenEmpty, d.AfterClear)
	}
	if d.FullThrew || !reflect.DeepEqual(d.Damaged, []string{"", ""}) || d.DamagedThenWritten != "fine" {
		t.Fatalf("full storage threw %v; damaged entries read %q, then %q", d.FullThrew, d.Damaged, d.DamagedThenWritten)
	}
	op := got.Opened
	if !op.FirstPrimed || op.FirstOpenedCount != 0 || !reflect.DeepEqual(op.FirstKinds, []string{"", "", "ask"}) || op.UnprimedKind != "" {
		t.Fatalf("first list: primed %v opened %d kinds %q unprimed %q", op.FirstPrimed, op.FirstOpenedCount, op.FirstKinds, op.UnprimedKind)
	}
	wantChange := map[string]any{"done": "unread", "fresh": "unread", "err": "error", "ask": "ask", "run": "", "abort": "unread"}
	if !reflect.DeepEqual(op.AfterChange, wantChange) {
		t.Fatalf("after a later list: %v", op.AfterChange)
	}
	wantOpen := map[string]any{"done": "", "fresh": "", "abort": "unread"}
	if !reflect.DeepEqual(op.AfterOpen, wantOpen) {
		t.Fatalf("after opening: %v", op.AfterOpen)
	}
	wantAgain := map[string]any{"done": "unread", "fresh": ""}
	if !reflect.DeepEqual(op.AfterAgain, wantAgain) {
		t.Fatalf("after it finishes again: %v", op.AfterAgain)
	}
	if op.Count != got.Limits.Opened || !op.NewestKept || !op.OldestGone {
		t.Fatalf("opened cap: %d kept (limit %d), newest %v, oldest gone %v", op.Count, got.Limits.Opened, op.NewestKept, op.OldestGone)
	}
	if !reflect.DeepEqual(op.AfterDrop, []any{false, true, true}) || op.KeyGoneWhenEmpty != nil || len(op.AfterClear) != 0 {
		t.Fatalf("opened go with the node %v, the key with the last of them %v, and with the device %v", op.AfterDrop, op.KeyGoneWhenEmpty, op.AfterClear)
	}
	// a row that says unread (Cursor's blue dot) is taken at its word, until opened here
	wantKinds := map[string]any{"ask": "ask", "run": "", "unread": "unread", "seen": "", "error": "error", "first": "", "dot": "unread", "dotOpened": "", "noDot": ""}
	if !reflect.DeepEqual(op.Kinds, wantKinds) {
		t.Fatalf("listDotKind: %v", op.Kinds)
	}
	if !reflect.DeepEqual(op.KeptUnread, []any{true, false, nil}) {
		t.Fatalf("the cached rows keep unread as said: %v", op.KeptUnread)
	}
	if got.Limits.Opened != 200 {
		t.Fatalf("opened limit %d", got.Limits.Opened)
	}
	rs := got.Restored
	if !rs.First || rs.Replay || rs.Older || rs.SameSumNewer || !rs.MatchHeld || rs.MatchOther || !rs.Different || !rs.MatchAfter {
		t.Fatalf("takeRestore / restoreMatch: first %v replay %v older %v same-sum %v match held %v other %v different %v after %v", rs.First, rs.Replay, rs.Older, rs.SameSumNewer, rs.MatchHeld, rs.MatchOther, rs.Different, rs.MatchAfter)
	}
	if !rs.Shape || !reflect.DeepEqual(rs.Keys, []string{"at", "sum"}) {
		t.Fatalf("a kept restore is {at,sum}, never the draft: shape %v keys %v", rs.Shape, rs.Keys)
	}
	if rs.MatchAfterSent || !rs.AfterSentSame || rs.AfterSentOlder {
		t.Fatalf("restoreSent: match %v, same words later %v, older event %v", rs.MatchAfterSent, rs.AfterSentSame, rs.AfterSentOlder)
	}
	if !rs.BadID || !rs.EmptyConv || rs.BadWrote || rs.EmptyWrote || !rs.OtherNode {
		t.Fatalf("ids: bad %v empty conv %v wrote %v/%v other node %v", rs.BadID, rs.EmptyConv, rs.BadWrote, rs.EmptyWrote, rs.OtherNode)
	}
	if rs.Count != got.Limits.Restored || got.Limits.Restored != 64 || !rs.OldestGone {
		t.Fatalf("restore cap: %d kept (limit %d), oldest gone %v", rs.Count, got.Limits.Restored, rs.OldestGone)
	}
	if !reflect.DeepEqual(rs.AfterDrop, []any{nil, true}) || len(rs.AfterClear) != 0 || rs.FullThrew {
		t.Fatalf("restores go with the node %v, with the device %v, full storage threw %v", rs.AfterDrop, rs.AfterClear, rs.FullThrew)
	}
	h := got.Held
	if !reflect.DeepEqual(h.ReadBeforeFlush, []string{"c-h"}) || h.StoredBeforeFlush != nil || !reflect.DeepEqual(h.StoredAfterFlush, []string{"c-h"}) {
		t.Fatalf("a held write: %+v", h)
	}
	if !reflect.DeepEqual(h.ReadAfterOtherWrite, []string{"c-other-tab"}) {
		t.Fatalf("what another page wrote is read: %+v", h.ReadAfterOtherWrite)
	}
	if len(h.AfterClearAndWait) != 0 {
		t.Fatalf("a held write outlived the device: %+v", h.AfterClearAndWait)
	}

	ac := got.AskCache
	wantAsk := map[string]any{
		"name": "ask_question", "summary": "s", "status": "completed",
		"ask": map[string]any{
			"id": "tc-hist", "title": "Pick",
			"questions": []any{map[string]any{"prompt": "Which?", "answers": []any{"Alpha"}, "other": "typed"}},
		},
	}
	if !reflect.DeepEqual(ac.Hist, wantAsk) {
		t.Fatalf("history ask kept %v", ac.Hist)
	}
	wantSkip := map[string]any{
		"name": "ask_question", "summary": "", "status": "completed",
		"ask": map[string]any{"id": "tc-skip", "skipped": true, "questions": []any{map[string]any{"prompt": "Q"}}},
	}
	if !reflect.DeepEqual(ac.Skip, wantSkip) || ac.DraftKey {
		t.Fatalf("skipped ask kept %v; a draft key in the cache %v", ac.Skip, ac.DraftKey)
	}
}
