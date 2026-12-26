package dsh

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
)

// jVal is one JSON value with object keys kept in file order. Editing the
// profile package.json goes through this so every key it does not touch
// stays, in the same order.
type jVal struct {
	kind string // object, array, raw
	keys []string
	vals []jVal
	raw  json.RawMessage
}

func parseJSON(raw []byte) (jVal, error) {
	dec := json.NewDecoder(bytes.NewReader(bytes.TrimSpace(raw)))
	dec.UseNumber()
	v, err := parseVal(dec)
	if err != nil {
		return jVal{}, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return jVal{}, fmt.Errorf("dsh: trailing data in package.json")
		}
		return jVal{}, err
	}
	return v, nil
}

func parseVal(dec *json.Decoder) (jVal, error) {
	tok, err := dec.Token()
	if err != nil {
		return jVal{}, err
	}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			var v jVal
			v.kind = "object"
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return jVal{}, err
				}
				key, ok := kt.(string)
				if !ok {
					return jVal{}, fmt.Errorf("dsh: package.json object key is not a string")
				}
				child, err := parseVal(dec)
				if err != nil {
					return jVal{}, err
				}
				v.keys = append(v.keys, key)
				v.vals = append(v.vals, child)
			}
			if _, err := dec.Token(); err != nil {
				return jVal{}, err
			}
			return v, nil
		case '[':
			var v jVal
			v.kind = "array"
			for dec.More() {
				child, err := parseVal(dec)
				if err != nil {
					return jVal{}, err
				}
				v.vals = append(v.vals, child)
			}
			if _, err := dec.Token(); err != nil {
				return jVal{}, err
			}
			return v, nil
		default:
			return jVal{}, fmt.Errorf("dsh: unexpected JSON delimiter")
		}
	default:
		b, err := json.Marshal(tok)
		if err != nil {
			return jVal{}, err
		}
		return jVal{kind: "raw", raw: b}, nil
	}
}

func (v jVal) get(key string) (jVal, bool) {
	if v.kind != "object" {
		return jVal{}, false
	}
	for i, k := range v.keys {
		if k == key {
			return v.vals[i], true
		}
	}
	return jVal{}, false
}

func (v *jVal) set(key string, child jVal) {
	for i, k := range v.keys {
		if k == key {
			v.vals[i] = child
			return
		}
	}
	v.keys = append(v.keys, key)
	v.vals = append(v.vals, child)
}

func (v *jVal) del(key string) {
	for i, k := range v.keys {
		if k == key {
			v.keys = append(v.keys[:i], v.keys[i+1:]...)
			v.vals = append(v.vals[:i], v.vals[i+1:]...)
			return
		}
	}
}

func (v jVal) marshal() ([]byte, error) {
	var b bytes.Buffer
	if err := writeVal(&b, v, 0); err != nil {
		return nil, err
	}
	b.WriteByte('\n')
	return b.Bytes(), nil
}

func writeVal(b *bytes.Buffer, v jVal, depth int) error {
	switch v.kind {
	case "object":
		if len(v.keys) == 0 {
			b.WriteString("{}")
			return nil
		}
		b.WriteString("{\n")
		for i, k := range v.keys {
			indent(b, depth+1)
			kb, err := json.Marshal(k)
			if err != nil {
				return err
			}
			b.Write(kb)
			b.WriteString(": ")
			if err := writeVal(b, v.vals[i], depth+1); err != nil {
				return err
			}
			if i+1 < len(v.keys) {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		indent(b, depth)
		b.WriteByte('}')
		return nil
	case "array":
		if len(v.vals) == 0 {
			b.WriteString("[]")
			return nil
		}
		b.WriteString("[\n")
		for i, child := range v.vals {
			indent(b, depth+1)
			if err := writeVal(b, child, depth+1); err != nil {
				return err
			}
			if i+1 < len(v.vals) {
				b.WriteByte(',')
			}
			b.WriteByte('\n')
		}
		indent(b, depth)
		b.WriteByte(']')
		return nil
	default:
		if len(v.raw) == 0 {
			b.WriteString("null")
			return nil
		}
		b.Write(v.raw)
		return nil
	}
}

func indent(b *bytes.Buffer, n int) {
	for i := 0; i < n; i++ {
		b.WriteString("  ")
	}
}

func rawString(s string) (jVal, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return jVal{}, err
	}
	return jVal{kind: "raw", raw: b}, nil
}

func (v jVal) str() (string, bool) {
	if v.kind != "raw" || len(v.raw) == 0 || v.raw[0] != '"' {
		return "", false
	}
	var s string
	if json.Unmarshal(v.raw, &s) != nil {
		return "", false
	}
	return s, true
}

// editProfile adds or removes the tether-dsh-bridge dependency and the
// matching dsh.profile.bundles entry. Every other key stays, in order.
func editProfile(src []byte, dep string, install bool) ([]byte, error) {
	root, err := parseJSON(src)
	if err != nil {
		return nil, err
	}
	if root.kind != "object" {
		return nil, fmt.Errorf("dsh: package.json must be an object")
	}
	_, hadDeps := root.get("dependencies")
	deps, ok := root.get("dependencies")
	if !ok {
		deps = jVal{kind: "object"}
	}
	if deps.kind != "object" {
		return nil, fmt.Errorf("dsh: package.json dependencies must be an object")
	}
	dshObj, ok := root.get("dsh")
	if !ok || dshObj.kind != "object" {
		return nil, fmt.Errorf("dsh: package.json has no dsh object")
	}
	profile, ok := dshObj.get("profile")
	if !ok || profile.kind != "object" {
		return nil, fmt.Errorf("dsh: package.json has no dsh.profile object")
	}
	bundles, ok := profile.get("bundles")
	if !ok || bundles.kind != "array" {
		return nil, fmt.Errorf("dsh: package.json has no dsh.profile.bundles array")
	}
	if install {
		val, err := rawString(dep)
		if err != nil {
			return nil, err
		}
		deps.set(PackageName, val)
		if !arrayHas(bundles, PackageName) {
			item, err := rawString(PackageName)
			if err != nil {
				return nil, err
			}
			bundles.vals = append(bundles.vals, item)
		}
	} else {
		deps.del(PackageName)
		bundles.vals = arrayDrop(bundles.vals, PackageName)
	}
	if install || hadDeps {
		root.set("dependencies", deps)
	}
	profile.set("bundles", bundles)
	dshObj.set("profile", profile)
	root.set("dsh", dshObj)
	return root.marshal()
}

func arrayHas(arr jVal, want string) bool {
	for _, v := range arr.vals {
		if s, ok := v.str(); ok && s == want {
			return true
		}
	}
	return false
}

func arrayDrop(vals []jVal, want string) []jVal {
	out := vals[:0]
	for _, v := range vals {
		if s, ok := v.str(); ok && s == want {
			continue
		}
		out = append(out, v)
	}
	if out == nil {
		out = []jVal{}
	}
	return out
}
