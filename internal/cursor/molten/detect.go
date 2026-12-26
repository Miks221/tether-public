package molten

import "strings"

// Surface is the Agents Window form node believes Cursor is showing.
type Surface string

const (
	SurfaceMolten     Surface = "molten"  // a Molten renderer runs under the main process
	SurfaceGlass      Surface = "glass"   // a Glass window's bridge is connected (or no Molten spec)
	SurfaceMoltenHint Surface = "molten?" // only the main log says Molten opens
	SurfaceGlassHint  Surface = "glass?"  // only the main log says the built-in window opens or Molten stopped
	SurfaceUnknown    Surface = "unknown"
)

// LogHint is the last decision line of Cursor's main log and whether it
// came from the log of the main process running now.
type LogHint struct {
	Verdict Verdict
	Current bool
}

// Signals are the only inputs recognition uses.
type Signals struct {
	Renderer bool // a Molten renderer among the main process's children
	Glass    bool // a bridge that reports a Glass window is connected
	Log      LogHint
}

// Recognition is one recognition's outcome: the spec it ran with, the
// surface, and the log hint the surface was decided from. Only Recognize
// makes one; the zero value has no spec and no surface.
type Recognition struct {
	spec    *Spec
	surface Surface
	log     LogHint
}

func (r Recognition) Spec() *Spec      { return r.spec }
func (r Recognition) Surface() Surface { return r.surface }
func (r Recognition) Log() LogHint     { return r.log }

// Recognize applies the rules in order: renderer, Glass window, log.
// Missing signals fall to molten? or unknown, never to glass. A version
// without a Molten spec is always Glass.
func Recognize(s *Spec, sig Signals) Recognition {
	return Recognition{spec: s, surface: surfaceOf(s, sig), log: sig.Log}
}

// Detect is Recognize's surface.
func Detect(s *Spec, sig Signals) Surface { return surfaceOf(s, sig) }

func surfaceOf(s *Spec, sig Signals) Surface {
	switch {
	case s == nil:
		return SurfaceGlass
	case sig.Renderer:
		return SurfaceMolten
	case sig.Glass:
		return SurfaceGlass
	}
	switch sig.Log.Verdict {
	case VerdictMolten:
		return SurfaceMoltenHint
	case VerdictBuiltin, VerdictStopping, VerdictFailed:
		return SurfaceGlassHint
	}
	return SurfaceUnknown
}

// rendererType is Chromium's argument for a renderer process.
const rendererType = "--type=renderer"

// HasRenderer reports whether one of cmdlines (the command lines of the
// main process's direct children) is a renderer carrying one of the spec's
// renderer arguments: both as whole arguments of the same command line
// (the marker may take a =value), before any "--".
func HasRenderer(s *Spec, cmdlines []string) bool {
	if s == nil {
		return false
	}
	for _, c := range cmdlines {
		renderer, marked := false, false
		for _, arg := range splitArgs(c) {
			if arg == "--" {
				break
			}
			if arg == rendererType {
				renderer = true
			}
			for _, m := range s.RendererArgs {
				if m != "" && (arg == m || strings.HasPrefix(arg, m+"=")) {
					marked = true
				}
			}
		}
		if renderer && marked {
			return true
		}
	}
	return false
}

// splitArgs splits a command line on blanks outside double quotes and
// drops the quotes.
func splitArgs(c string) []string {
	var out []string
	var b strings.Builder
	quoted, inArg := false, false
	for _, r := range c {
		switch {
		case r == '"':
			quoted, inArg = !quoted, true
		case (r == ' ' || r == '\t') && !quoted:
			if inArg {
				out = append(out, b.String())
				b.Reset()
				inArg = false
			}
		default:
			b.WriteRune(r)
			inArg = true
		}
	}
	if inArg {
		out = append(out, b.String())
	}
	return out
}
