package launch

import "time"

// maxTree bounds a process tree walk.
const maxTree = 4096

// procNode is one process of a snapshot.
type procNode struct {
	PID, PPID int
	Created   time.Time
}

// treeOf returns root followed by its descendants (nil when root is not in
// procs). Windows keeps a process's parent id after the parent has exited,
// so a new process that reused that id would seem to adopt the orphan: a
// process counts as a child only when it was not created before its parent
// (the same clock tick counts as after).
func treeOf(root int, procs []procNode) []procNode {
	children := map[int][]procNode{}
	var top procNode
	found := false
	for _, p := range procs {
		if p.PID == root {
			top, found = p, true
		}
		if p.PID != p.PPID {
			children[p.PPID] = append(children[p.PPID], p)
		}
	}
	if !found {
		return nil
	}
	out := []procNode{top}
	seen := map[int]bool{root: true}
	for i := 0; i < len(out) && len(out) < maxTree; i++ {
		parent := out[i]
		for _, c := range children[parent.PID] {
			if seen[c.PID] || c.Created.Before(parent.Created) {
				continue
			}
			seen[c.PID] = true
			out = append(out, c)
		}
	}
	return out
}
