package plugin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
)

const maxArgs = 16 << 10

// checkArgs accepts an object of at most 16 KiB whose keys are exactly the
// declared parameters. A string is also accepted where the manifest asks for
// a bool or an int, so `tether plugin run --arg n=3` works without the CLI
// knowing the type. Unknown keys are refused rather than dropped.
func (a Action) checkArgs(raw json.RawMessage) (map[string]any, error) {
	if len(raw) > maxArgs {
		return nil, fmt.Errorf("arguments are larger than 16 KiB")
	}
	if len(bytes.TrimSpace(raw)) == 0 || string(raw) == "null" {
		raw = []byte("{}")
	}
	var obj map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(raw))
	if err := dec.Decode(&obj); err != nil || dec.More() {
		return nil, fmt.Errorf("arguments must be an object")
	}
	if obj == nil {
		obj = map[string]json.RawMessage{}
	}
	known := make(map[string]Param, len(a.Params))
	for _, p := range a.Params {
		known[p.Name] = p
	}
	for k := range obj {
		if _, ok := known[k]; !ok {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
	}
	out := make(map[string]any, len(obj))
	for _, p := range a.Params {
		v, ok := obj[p.Name]
		if !ok || string(v) == "null" {
			if p.Required {
				return nil, fmt.Errorf("argument %q is required", p.Name)
			}
			continue
		}
		got, err := p.coerce(v)
		if err != nil {
			return nil, err
		}
		out[p.Name] = got
	}
	return out, nil
}

func (p Param) coerce(raw json.RawMessage) (any, error) {
	switch p.Type {
	case "string", "enum":
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, fmt.Errorf("argument %q must be a string", p.Name)
		}
		if p.Type == "enum" && !contains(p.Values, s) {
			return nil, fmt.Errorf("argument %q is not one of %s", p.Name, strings.Join(p.Values, ", "))
		}
		if p.re != nil && !p.re.MatchString(s) {
			return nil, fmt.Errorf("argument %q does not match its pattern", p.Name)
		}
		return s, nil
	case "bool":
		if string(raw) == "true" || string(raw) == "false" {
			return string(raw) == "true", nil
		}
		var s string
		if json.Unmarshal(raw, &s) == nil && (s == "true" || s == "false") {
			return s == "true", nil
		}
		return nil, fmt.Errorf("argument %q must be a bool", p.Name)
	case "int":
		n, ok := integerValue(raw)
		if !ok {
			return nil, fmt.Errorf("argument %q must be an integer", p.Name)
		}
		return n, nil
	default:
		return nil, fmt.Errorf("argument %q has an unknown type", p.Name)
	}
}

func integerValue(raw json.RawMessage) (int64, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if dec.Decode(&v) != nil || dec.More() {
		return 0, false
	}
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return n, err == nil
	case string:
		n, err := strconv.ParseInt(t, 10, 64)
		return n, err == nil
	default:
		return 0, false
	}
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}
