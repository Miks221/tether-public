package plugin

import (
	"fmt"
	"slices"
	"sort"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// Requirements selects named host capabilities, never code, a signing
// identity, files or arguments. New names are opt-in on the host.
type Requirements struct {
	Capabilities []string `toml:"capabilities"`
}

const (
	live      = "cursor.activity.live"
	tools     = "cursor.activity.tools"
	thinking  = "cursor.activity.thinking"
	shortcode = "cursor.model.shortcode"
	chip      = "cursor.model.chip"
)

var modelFeatures = map[string]string{shortcode: "molten-shortcode", chip: "molten-model-chip"}

func (m Manifest) checkRequirements() error {
	caps := m.Requires.Capabilities
	seen := map[string]bool{}
	for _, name := range caps {
		if m.Mode != modeService {
			return fmt.Errorf("capabilities require service mode")
		}
		if seen[name] {
			return fmt.Errorf("repeated capability %q", name)
		}
		seen[name] = true
		perm := permActivity
		switch name {
		case live:
		case tools, thinking:
			if !slices.Contains(caps, live) {
				return fmt.Errorf("%s requires %s", name, live)
			}
		case shortcode, chip:
			perm = permPatch
		default:
			return fmt.Errorf("unknown capability %q", name)
		}
		if !m.hasPerm(perm) {
			return fmt.Errorf("%s requires permission %s", name, perm)
		}
	}
	return nil
}

// PatchPlan is the immutable input to a rebuild. Shared features are a set,
// not new owner ticks. Recomputing the union removes only the last reference.
type PatchPlan struct {
	Units    []adapters.Unit
	Features []string
}

func (p *PatchPlan) add(mf Manifest, flags map[string]bool, grants []string) {
	if mf.Mode != modeService || !mf.hasPerm(permPatch) || !slices.Contains(grants, permPatch) {
		return
	}
	for _, u := range mf.PatchUnits {
		if flags[u.ID] {
			p.Units = append(p.Units, adapters.Unit{Plugin: mf.ID, ID: u.ID, Needs: u.Needs, Files: slices.Clone(u.Files)})
		}
	}
	caps := mf.Requires.Capabilities
	for _, cap := range []string{shortcode, chip} {
		if slices.Contains(caps, cap) || cap == shortcode && slices.Contains(caps, chip) {
			name := modelFeatures[cap]
			if !slices.Contains(p.Features, name) {
				p.Features = append(p.Features, name)
			}
		}
	}
}

func (p PatchPlan) sorted() PatchPlan {
	sort.Slice(p.Units, func(i, j int) bool {
		a, b := p.Units[i], p.Units[j]
		if a.Plugin != b.Plugin {
			return a.Plugin < b.Plugin
		}
		return a.ID < b.ID
	})
	return p
}

// Effective retains the order of the manual choices. A disabled extension
// cannot be turned on by a plugin.
func (p PatchPlan) Effective(manual []string, ext bool) []string {
	if !ext {
		return nil
	}
	out := slices.Clone(manual)
	for _, name := range p.Features {
		if !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	return out
}

type CapabilityInfo struct {
	Name  string `json:"name"`
	State string `json:"state"`
}

// These are subscription states, not a promise that any particular
// generation supplies live deltas.
func (m *Manager) capabilityInfo(mf Manifest, granted []string, running bool) []CapabilityInfo {
	var info []CapabilityInfo
	var features map[string]string
	for _, name := range mf.Requires.Capabilities {
		state := "inactive"
		if feature, patch := modelFeatures[name]; patch {
			if running && slices.Contains(granted, permPatch) {
				state = "blocked"
				if m.opt.PatchBridge && m.opt.FeatureStates != nil {
					if features == nil {
						features = m.opt.FeatureStates()
					}
					if v := features[feature]; v != "" {
						state = v
					} else if features != nil {
						state = adapters.FeatureUnsupported
					}
				}
			}
		} else if running && slices.Contains(granted, permActivity) {
			state = "subscribed"
		}
		info = append(info, CapabilityInfo{Name: name, State: state})
	}
	return info
}
