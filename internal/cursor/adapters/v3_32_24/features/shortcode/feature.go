// Package shortcode is the molten-shortcode patch: a model shortcode at the
// start of a Molten composer message picks the model for that turn and for
// later sends in the same session.
package shortcode

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"errors"
	"regexp"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/web"
)

const (
	Name      = "molten-shortcode"
	EngineRel = "molten/dist/engine/engine.cjs"
	ScriptRel = "molten/dist/engine/tether-shortcode.cjs"
	// engineHash is the full SHA-256 of Cursor 3.32.25 molten/dist/engine/engine.cjs.
	// testdata keeps that hash and the anchor neighborhood, not the file.
	engineHash = "83fa4fc057363325b3a95850b8b01e3a61c1fd531a0ebeaeefcf7e82f3b1f165"
	// Anchor wraps the handlers of the pr, agents, interactions and queue
	// rpc edges. A failed require leaves e as it was.
	Anchor = "function sk(r,e){"
	armed  = Anchor + `e=(()=>{try{return require("./tether-shortcode.cjs").wrap(r,e)}catch{return e}})();`

	coreBegin = "// tether:core-begin"
	coreEnd   = "// tether:core-end"
)

//go:embed engine.cjs
var engineTemplate string

// sharedJS is the catalog, variant and rich-text block both the engine
// script and the renderer snippet use.
//
//go:embed shared.js
var sharedJS string

// coreForbidden is what the fenced block of shortcode.js must not use: the
// engine loads it as CommonJS with no network.
var coreForbidden = regexp.MustCompile(`\bimport\b|\bfetch\b|import\.meta|export\s+default|\brequire\s*\(`)

var exportPrefix = regexp.MustCompile(`(?m)^export `)

// Feature is the 3.32.25 molten-shortcode patch. It carries no key. A
// missing anchor is unsupported-build and the engine is left as it was.
func Feature() adapters.Feature {
	return adapters.Feature{
		Name:  Name,
		Files: []string{EngineRel},
		NewFiles: []adapters.NewFile{{
			Rel:  ScriptRel,
			Mode: 0o600,
		}},
		Builds: map[string]map[string]string{
			"3.32.25": {EngineRel: engineHash},
		},
		Anchor: func(rel string, original []byte) int {
			if rel != EngineRel {
				return 0
			}
			return bytes.Count(original, []byte(Anchor))
		},
		MissUnsupported: true,
		Transform: func(rel string, original []byte) ([]byte, error) {
			switch rel {
			case EngineRel:
				return patchEngine(original)
			case ScriptRel:
				return Script()
			default:
				return nil, errors.New("molten-shortcode: unexpected file")
			}
		},
	}
}

func patchEngine(original []byte) ([]byte, error) {
	if bytes.Count(original, []byte(Anchor)) != 1 {
		return nil, errors.New("molten-shortcode: anchor is not unique")
	}
	return bytes.Replace(original, []byte(Anchor), []byte(armed), 1), nil
}

// Core returns the fenced pure block of the phone's shortcode.js, with the
// export keywords removed. It fails when the fence is missing, repeated, or
// the block loads modules or calls the network.
func Core(src []byte) (string, error) {
	s := string(src)
	if strings.Count(s, coreBegin) != 1 || strings.Count(s, coreEnd) != 1 {
		return "", errors.New("molten-shortcode: shortcode.js core fence")
	}
	i := strings.Index(s, coreBegin) + len(coreBegin)
	j := strings.Index(s, coreEnd)
	if j < i {
		return "", errors.New("molten-shortcode: shortcode.js core fence order")
	}
	core := s[i:j]
	if m := coreForbidden.FindString(core); m != "" {
		return "", errors.New("molten-shortcode: shortcode.js core uses " + m)
	}
	return exportPrefix.ReplaceAllString(core, ""), nil
}

// Script renders tether-shortcode.cjs from the phone's shortcode core, the
// family table and the engine template.
func Script() ([]byte, error) {
	return Render(engineTemplate)
}

// Render fills a template's __CORE__ (the phone's shortcode core as an
// expression), __FAMILIES__ (the family table JSON) and __SHARED__ (the
// catalog, variant and rich-text block, which reads core). Every
// placeholder must be in the template.
func Render(template string) ([]byte, error) {
	for _, p := range []string{"__CORE__", "__FAMILIES__", "__SHARED__"} {
		if !strings.Contains(template, p) {
			return nil, errors.New("molten-shortcode: template placeholder missing")
		}
	}
	src, err := web.ReadApp("shortcode.js")
	if err != nil {
		return nil, err
	}
	core, err := Core(src)
	if err != nil {
		return nil, err
	}
	raw, err := web.ReadApp("shortcode-families.json")
	if err != nil {
		return nil, err
	}
	var fam bytes.Buffer
	if err := json.Compact(&fam, raw); err != nil {
		return nil, err
	}
	iife := "(() => {\n" + core + "\nreturn { useFamilies, parse, resolve, choice, parseAt };\n})()"
	out := strings.NewReplacer("__CORE__", iife, "__FAMILIES__", fam.String(), "__SHARED__", sharedJS).Replace(template)
	return []byte(out), nil
}
