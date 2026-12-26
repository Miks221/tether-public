package capability

import (
	"fmt"
	"regexp"
	"sort"
	"sync"
)

// dynamicAction is plugin.<id>.<action>. The id and the action are the same
// shapes the manifest allows, so a grant cannot name a path the loader would
// refuse. Spend actions are simply never registered; this pattern cannot
// tell them apart.
var dynamicAction = regexp.MustCompile(`^plugin\.[a-z][a-z0-9-]{1,31}\.[a-z][a-z0-9_-]{0,31}$`)

var (
	dynamicMu  sync.RWMutex
	dynamicSet = map[Action]struct{}{}
)

// IsDynamic reports whether a has the shape of a plugin action name.
// It does not mean the action is registered.
func IsDynamic(a Action) bool { return dynamicAction.MatchString(string(a)) }

// RegisterDynamic adds one plugin action to the table Known consults.
// A static name, or a string that is not a plugin action, is refused.
// Registering the same name twice is fine.
func RegisterDynamic(a Action) error {
	if knownStatic(a) || !IsDynamic(a) {
		return fmt.Errorf("%w %q", ErrUnknownAction, a)
	}
	dynamicMu.Lock()
	dynamicSet[a] = struct{}{}
	dynamicMu.Unlock()
	return nil
}

// UnregisterDynamic removes one plugin action. A name that was not
// registered is left absent.
func UnregisterDynamic(a Action) {
	dynamicMu.Lock()
	delete(dynamicSet, a)
	dynamicMu.Unlock()
}

// Dynamic returns the registered plugin actions in stable order, for
// `tether capabilities`. None of them are in DefaultSet.
func Dynamic() []Action {
	dynamicMu.RLock()
	defer dynamicMu.RUnlock()
	out := make([]Action, 0, len(dynamicSet))
	for a := range dynamicSet {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
