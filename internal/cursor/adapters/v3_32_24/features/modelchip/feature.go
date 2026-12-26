// Package modelchip is the molten-model-chip point: the renderer bundle
// side of the desktop shortcode. Before a composer message leaves the window
// it resolves a leading shortcode, picks that model through Cursor's own
// select function, so the model button shows it and the session keeps it.
// The code itself is stripped by molten-shortcode in the engine, which this
// point needs in the same rebuild.
package modelchip

import (
	"bytes"
	_ "embed"
	"errors"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/features/shortcode"
)

const (
	Name = "molten-model-chip"
	// Needs is the engine point this one builds on.
	Needs = "molten-shortcode"
	// RendererRel is the 3.32.25 Molten renderer bundle. Its name carries a
	// content hash, so another build names another file.
	RendererRel = "molten/dist/renderer/assets/startup-shared-BuUzcSEv.js"
	// rendererHash is the full SHA-256 of that bundle. testdata keeps the
	// hash and synthetic stubs with the required function headers.
	rendererHash = "74438310b90b7a11c14ca0fa75cdfb9ef6f8665a04bca319d4f9db6ab61a529f"
	// Call opens each entry. kW().picker.models is the window's model
	// catalog, SW(selection, sessionIdOrNull, surface) its model pick and
	// uW(sessionId) the session's surface.
	Call = "e=__tetherShortcode.before(e,()=>kW()?.picker?.models,SW,uW);"
)

// Entries are the three send entries Call opens: a new turn, a queued turn
// and a steer. Each takes the composer submission as e.
var Entries = []string{"async function FW(e){", "function $Bn(e){", "function eVn(e){"}

// Defs are the functions Call names. They are checked, not rewritten.
var Defs = []string{"function SW(e,t,n){", "function kW(){", "function uW(e){"}

//go:embed renderer.js
var rendererTemplate string

func filesFor(version string) []string {
	if version == "3.32.25" {
		return []string{RendererRel}
	}
	return nil
}

// Feature is the registered point. It carries no key.
func Feature() adapters.Feature {
	return adapters.Feature{
		Name:     Name,
		FilesFor: filesFor,
		Requires: []string{Needs},
		Builds: map[string]map[string]string{
			"3.32.25": {RendererRel: rendererHash},
		},
		Anchor: func(rel string, original []byte) int {
			if rel != RendererRel {
				return 0
			}
			return anchors(original)
		},
		MissUnsupported: true,
		Transform: func(rel string, original []byte) ([]byte, error) {
			if rel != RendererRel {
				return nil, errors.New("molten-model-chip: unexpected file")
			}
			return patchRenderer(original)
		},
	}
}

// anchors folds the count of every entry and definition into the one number
// the installer reads: 0 when any is missing, 1 when each is there once,
// otherwise the largest count.
func anchors(original []byte) int {
	most := 0
	for _, a := range append(append([]string{}, Entries...), Defs...) {
		n := bytes.Count(original, []byte(a))
		if n == 0 {
			return 0
		}
		most = max(most, n)
	}
	return most
}

// Snippet renders the inline block that defines __tetherShortcode from the
// phone's shortcode core, the family table and the shared catalog block.
func Snippet() ([]byte, error) {
	return shortcode.Render(rendererTemplate)
}

func patchRenderer(original []byte) ([]byte, error) {
	if anchors(original) != 1 {
		return nil, errors.New("molten-model-chip: anchors are not unique")
	}
	snippet, err := Snippet()
	if err != nil {
		return nil, err
	}
	out := original
	for _, e := range Entries {
		out = bytes.Replace(out, []byte(e), []byte(e+Call), 1)
	}
	return append(snippet, out...), nil
}
