package main

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// fullDeviceBody is the 24-character body of a device id. The prefix is
// compared separately so a lowercase dev_ still counts as an id.
var fullDeviceBody = regexp.MustCompile(`^[A-Z2-7]{24}$`)

// classifyDeviceRef reports the token to send and whether it still has to
// be looked up as a short number. A token that starts with dev_ is never a
// short number: a well-formed id is canonicalized, and anything else is
// left for the node to refuse as an id.
func classifyDeviceRef(token string) (string, bool, error) {
	token = strings.TrimSpace(token)
	if token == "" {
		return "", false, cliUsage("device id required (see tether devices list)")
	}
	if strings.HasPrefix(strings.ToLower(token), "dev_") {
		if id, ok := canonicalDeviceID(token); ok {
			return id, false, nil
		}
		return token, false, nil
	}
	return token, true, nil
}

func canonicalDeviceID(token string) (string, bool) {
	token = strings.TrimSpace(token)
	if len(token) != 28 || !strings.EqualFold(token[:4], "dev_") {
		return "", false
	}
	body := strings.ToUpper(token[4:])
	if !fullDeviceBody.MatchString(body) {
		return "", false
	}
	return "dev_" + body, true
}

// resolveDeviceRef turns a device id or a unique short number into the
// device id. An unknown or ambiguous short number is a usage error and
// names the candidates; it never picks one.
func resolveDeviceRef(call func(string, any) (json.RawMessage, error), token string) (string, error) {
	got, lookup, err := classifyDeviceRef(token)
	if err != nil || !lookup {
		return got, err
	}
	raw, err := call("devices.list", map[string]any{})
	if err != nil {
		return "", err
	}
	return matchDeviceShort(strings.TrimSpace(token), raw)
}

func matchDeviceShort(token string, raw json.RawMessage) (string, error) {
	var list []struct {
		ID    string `json:"id"`
		Name  string `json:"name"`
		Short string `json:"short"`
	}
	if err := json.Unmarshal(raw, &list); err != nil {
		return "", fmt.Errorf("devices.list: %w", err)
	}
	var hits []deviceRef
	for _, d := range list {
		if d.Short != "" && strings.EqualFold(d.Short, token) {
			hits = append(hits, deviceRef{ID: d.ID, Name: d.Name, Short: d.Short})
		}
	}
	switch len(hits) {
	case 1:
		return hits[0].ID, nil
	case 0:
		all := make([]deviceRef, 0, len(list))
		for _, d := range list {
			if d.Short == "" {
				continue
			}
			all = append(all, deviceRef{ID: d.ID, Name: d.Name, Short: d.Short})
		}
		return "", cliUsage(shortMiss(token, all, false))
	default:
		return "", cliUsage(shortMiss(token, hits, true))
	}
}

type deviceRef struct {
	ID, Name, Short string
}

func shortMiss(token string, rows []deviceRef, ambiguous bool) string {
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Short != rows[j].Short {
			return rows[i].Short < rows[j].Short
		}
		return rows[i].Name < rows[j].Name
	})
	var b strings.Builder
	if ambiguous {
		fmt.Fprintf(&b, "%s matches more than one device:\n", token)
	} else {
		fmt.Fprintf(&b, "%s is not a short number on this computer:\n", token)
	}
	if len(rows) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, d := range rows {
		name := strings.TrimSpace(d.Name)
		if name == "" {
			name = "device"
		}
		fmt.Fprintf(&b, "  %s（%s）\n", printable(clip(oneLine(name), 40)), strings.ToUpper(d.Short))
	}
	b.WriteString("use the full id from tether devices list")
	return b.String()
}

// bindDeviceRefs resolves id and ids on a devices verb after the flags
// are parsed. assign, when set, receives each resolved single id so the
// printed line names the device id rather than the short number.
func bindDeviceRefs(c *cliCommon, assign func(string)) {
	c.before = func(call func(string, any) (json.RawMessage, error), action string, args any) (string, any, error) {
		m, ok := args.(map[string]any)
		if !ok {
			return action, args, nil
		}
		var raw json.RawMessage
		var loaded bool
		var loadErr error
		one := func(token string) (string, error) {
			got, lookup, err := classifyDeviceRef(token)
			if err != nil || !lookup {
				return got, err
			}
			if !loaded {
				raw, loadErr = call("devices.list", map[string]any{})
				loaded = true
			}
			if loadErr != nil {
				return "", loadErr
			}
			return matchDeviceShort(strings.TrimSpace(token), raw)
		}
		if id, ok := m["id"].(string); ok {
			got, err := one(id)
			if err != nil {
				return "", nil, err
			}
			m["id"] = got
			if assign != nil {
				assign(got)
			}
		}
		if ids, ok := m["ids"].([]string); ok {
			out := make([]string, len(ids))
			for i, id := range ids {
				got, err := one(id)
				if err != nil {
					return "", nil, err
				}
				out[i] = got
			}
			m["ids"] = out
		}
		return action, m, nil
	}
}
