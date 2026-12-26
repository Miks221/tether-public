package adapters

import (
	"cmp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Miks221/tether-public/internal/cursor/molten"
)

// Molten bundles are registered apart from the bridge adapters: a Cursor
// version can have a bridge and still have no Molten bundle.
var (
	moltenMu  sync.RWMutex
	moltenReg = map[string]Bundle{}
)

// MoltenRegistration is one version's bundle, as RegisterMolten stored it.
type MoltenRegistration struct {
	Version string
	Bundle  Bundle
}

// RegisterMolten registers one Cursor version's Molten bundle. bundle is
// called once, here; a nil bundle, a bundle without a surface, or a second
// registration for the version panics.
func RegisterMolten(version string, bundle func() Bundle) {
	if version == "" || bundle == nil {
		panic("cursor molten: empty registration")
	}
	b := bundle()
	if b.Surface == nil {
		panic("cursor molten: nil spec for " + version)
	}
	moltenMu.Lock()
	defer moltenMu.Unlock()
	if _, ok := moltenReg[version]; ok {
		panic("cursor molten: duplicate spec for " + version)
	}
	moltenReg[version] = b
}

// MoltenFor returns the Molten spec registered for version, or nil when
// that version has none.
func MoltenFor(version string) *molten.Spec {
	b := MoltenBundleFor(version)
	if b == nil {
		return nil
	}
	return b.Surface
}

// MoltenBundleFor returns a copy of the bundle registered for version, or
// nil when that version has none.
func MoltenBundleFor(version string) *Bundle {
	moltenMu.RLock()
	defer moltenMu.RUnlock()
	b, ok := moltenReg[version]
	if !ok {
		return nil
	}
	return &b
}

// MoltenSpecs returns every registered Molten spec, ordered by version.
func MoltenSpecs() []*molten.Spec {
	regs := MoltenRegistrations()
	out := make([]*molten.Spec, 0, len(regs))
	for _, r := range regs {
		out = append(out, r.Bundle.Surface)
	}
	return out
}

// MoltenRegistrations returns every registered bundle, ordered by
// compareCursorVersion. Each bundle is a copy. The last entry is the
// greatest version.
func MoltenRegistrations() []MoltenRegistration {
	moltenMu.RLock()
	defer moltenMu.RUnlock()
	versions := make([]string, 0, len(moltenReg))
	for v := range moltenReg {
		versions = append(versions, v)
	}
	slices.SortFunc(versions, compareCursorVersion)
	out := make([]MoltenRegistration, 0, len(versions))
	for _, v := range versions {
		out = append(out, MoltenRegistration{Version: v, Bundle: moltenReg[v]})
	}
	return out
}

// compareCursorVersion orders dotted versions. Each segment's leading
// digits are an integer (a missing segment is 0, so 3.4 equals 3.4.0 and
// 3.01 equals 3.1). The same integer with a suffix sorts before the bare
// integer; suffixes compare as text. A segment with no leading digits, or
// whose digits overflow int64, sorts before every numeric segment.
func compareCursorVersion(a, b string) int {
	as := strings.Split(a, ".")
	bs := strings.Split(b, ".")
	n := max(len(as), len(bs))
	for i := 0; i < n; i++ {
		var aseg, bseg string
		if i < len(as) {
			aseg = as[i]
		}
		if i < len(bs) {
			bseg = bs[i]
		}
		an, asuf, aok := versionSegment(aseg)
		bn, bsuf, bok := versionSegment(bseg)
		switch {
		case aok && bok:
			if an != bn {
				return cmp.Compare(an, bn)
			}
			switch {
			case asuf != "" && bsuf == "":
				return -1
			case asuf == "" && bsuf != "":
				return 1
			}
			if c := strings.Compare(asuf, bsuf); c != 0 {
				return c
			}
		case !aok && bok:
			return -1
		case aok && !bok:
			return 1
		default:
			if c := strings.Compare(aseg, bseg); c != 0 {
				return c
			}
		}
	}
	return 0
}

// versionSegment splits s into a leading integer and the suffix after it.
// ok is false when s has no leading digit or the integer does not fit in
// an int64. An empty segment is 0 with no suffix.
func versionSegment(s string) (n int64, suffix string, ok bool) {
	if s == "" {
		return 0, "", true
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, s, false
	}
	num, err := strconv.ParseInt(s[:i], 10, 64)
	if err != nil {
		return 0, s, false
	}
	return num, s[i:], true
}
