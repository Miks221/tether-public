package web

import (
	"context"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// TestPWAReadSeenOnlyWhenOpeningCursor: prefetch, catch-up and older
// pages send conversation.read without seen; loadThread on a Cursor
// conversation is the one that sets seen:true.
func TestPWAReadSeenOnlyWhenOpeningCursor(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS seen checks run where it is")
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "seen.mjs"))
	app, _ := filepath.Abs(filepath.Join("app", "app.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, nodeBin, script, app).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok {
			t.Fatalf("node seen.mjs: %v\n%s", err, ee.Stderr)
		}
		t.Fatal(err)
	}
	var got struct {
		Prefetch     []string `json:"prefetch"`
		Older        []string `json:"older"`
		Pull         []string `json:"pull"`
		Thread       []string `json:"thread"`
		Marks        bool     `json:"marks"`
		PrefetchSeen bool     `json:"prefetchSeen"`
		OlderSeen    bool     `json:"olderSeen"`
		PullSeen     bool     `json:"pullSeen"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode: %v\n%s", err, out)
	}
	if !reflect.DeepEqual(got.Prefetch, []string{"{ id, limit: 40 }"}) || got.PrefetchSeen {
		t.Fatalf("prefetchThreads: %+v", got)
	}
	if !reflect.DeepEqual(got.Older, []string{"{ id, before_rowid: state.nextBefore, limit: 40 }"}) || got.OlderSeen {
		t.Fatalf("loadOlder: %+v", got)
	}
	if !reflect.DeepEqual(got.Pull, []string{"{ id: state.id, after_rowid: state.lastRow, limit: 100 }"}) || got.PullSeen {
		t.Fatalf("pullNew: %+v", got)
	}
	if !got.Marks || !reflect.DeepEqual(got.Thread, []string{"args"}) {
		t.Fatalf("loadThread: %+v", got)
	}
}
