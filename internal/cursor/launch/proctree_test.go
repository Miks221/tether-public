package launch

import (
	"fmt"
	"testing"
	"time"
)

func TestTreeOfFollowsCreationOrder(t *testing.T) {
	t0 := time.Unix(1_800_000_000, 0)
	procs := []procNode{
		{PID: 4, PPID: 0, Created: t0.Add(-time.Hour)},
		{PID: 100, PPID: 4, Created: t0},                        // root
		{PID: 101, PPID: 100, Created: t0.Add(time.Second)},     // child
		{PID: 102, PPID: 101, Created: t0.Add(2 * time.Second)}, // grandchild
		{PID: 103, PPID: 100, Created: t0},                      // same clock tick as the root: a child
		{PID: 104, PPID: 100, Created: t0.Add(-time.Minute)},    // older than its "parent": an orphan whose parent id 100 was reused
		{PID: 105, PPID: 104, Created: t0.Add(time.Minute)},     // below the orphan
		{PID: 200, PPID: 4, Created: t0.Add(time.Second)},       // unrelated
		{PID: 300, PPID: 300, Created: t0},                      // its own parent
	}
	got := fmt.Sprint(pids(treeOf(100, procs)))
	if want := "[100 101 103 102]"; got != want {
		t.Fatalf("tree %s, want %s", got, want)
	}
	if tree := treeOf(999, procs); tree != nil {
		t.Fatalf("a root that is not in the snapshot: %v", pids(tree))
	}
	// without creation times the walk follows parent ids only
	var bare []procNode
	for _, p := range procs {
		bare = append(bare, procNode{PID: p.PID, PPID: p.PPID})
	}
	if got := fmt.Sprint(pids(treeOf(100, bare))); got != "[100 101 103 104 102 105]" {
		t.Fatalf("by parent id: %s", got)
	}
	// a cycle of parent ids ends
	cycle := []procNode{{PID: 1, PPID: 2, Created: t0}, {PID: 2, PPID: 1, Created: t0}}
	if got := fmt.Sprint(pids(treeOf(1, cycle))); got != "[1 2]" {
		t.Fatalf("cycle: %s", got)
	}
}

func pids(tree []procNode) []int {
	out := make([]int, len(tree))
	for i, p := range tree {
		out[i] = p.PID
	}
	return out
}
