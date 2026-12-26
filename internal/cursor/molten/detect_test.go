package molten

import (
	"testing"
	"time"
)

const (
	renderer      = `"/Apps/Fake.app/Contents/Frameworks/Fake Helper (Renderer).app/Contents/MacOS/Fake Helper (Renderer)" --type=renderer --fake-agents-renderer --lang=en`
	rendererValue = `C:\Fake\Fake.exe --type=renderer --fake-agents-renderer=1`
	plainRenderer = `"/Apps/Fake.app/Contents/Frameworks/Fake Helper (Renderer).app/Contents/MacOS/Fake Helper (Renderer)" --type=renderer --lang=en`
	gpu           = `/Apps/Fake.app/Contents/Frameworks/Fake Helper (GPU).app/Contents/MacOS/Fake Helper (GPU) --type=gpu-process`
	lookalike     = `/x/Fake --type=renderer --fake-agents-renderer-old --title=--fake-agents-renderer.txt`
)

func TestSurfaceMoltenRenderer(t *testing.T) {
	s := testSpec()
	for _, cmd := range []string{renderer, rendererValue} {
		if !HasRenderer(s, []string{gpu, cmd}) {
			t.Fatalf("renderer not seen in %q", cmd)
		}
	}
	got := Detect(s, Signals{Renderer: HasRenderer(s, []string{plainRenderer, renderer})})
	if got != SurfaceMolten {
		t.Fatalf("surface %q, want molten", got)
	}
	// the renderer outranks a Glass window and any log line
	got = Detect(s, Signals{Renderer: true, Glass: true, Log: LogHint{Verdict: VerdictStopping, Current: true}})
	if got != SurfaceMolten {
		t.Fatalf("renderer with a Glass window: %q", got)
	}
	if HasRenderer(s, []string{plainRenderer, gpu, lookalike}) {
		t.Fatal("a renderer without the marker argument counted")
	}
	if HasRenderer(nil, []string{renderer}) {
		t.Fatal("no spec, no renderer")
	}
}

func TestSurfaceGlassWindow(t *testing.T) {
	s := testSpec()
	for _, log := range []LogHint{{}, {Verdict: VerdictMolten, Current: true}, {Verdict: VerdictBuiltin}} {
		if got := Detect(s, Signals{Glass: true, Log: log}); got != SurfaceGlass {
			t.Fatalf("Glass window with log %+v: %q", log, got)
		}
	}
}

func TestSurfaceLogHint(t *testing.T) {
	s := testSpec()
	cases := []struct {
		log  LogHint
		want Surface
	}{
		{LogHint{Verdict: VerdictMolten, Current: true}, SurfaceMoltenHint},
		{LogHint{Verdict: VerdictMolten}, SurfaceMoltenHint},
		{LogHint{Verdict: VerdictBuiltin, Current: true}, SurfaceGlassHint},
		{LogHint{Verdict: VerdictStopping}, SurfaceGlassHint},
		{LogHint{Verdict: VerdictFailed, Current: true}, SurfaceGlassHint},
	}
	for _, c := range cases {
		if got := Detect(s, Signals{Log: c.log}); got != c.want {
			t.Errorf("log %+v: %q, want %q", c.log, got, c.want)
		}
	}
}

func TestSurfaceUnknown(t *testing.T) {
	s := testSpec()
	if got := Detect(s, Signals{}); got != SurfaceUnknown {
		t.Fatalf("no signal: %q", got)
	}
	if got := Detect(s, Signals{Log: LogHint{Verdict: "garbled"}}); got != SurfaceUnknown {
		t.Fatalf("an unknown verdict: %q", got)
	}
	ok, reason := Admission{Enabled: true, Seen: Recognize(s, Signals{}), DaemonOK: true}.Check()
	if ok || reason != ReasonSurface {
		t.Fatalf("unknown must be read-only: %v %q", ok, reason)
	}
	// a version without a Molten spec is Glass, whatever the signals say
	if got := Detect(nil, Signals{Renderer: true, Log: LogHint{Verdict: VerdictMolten, Current: true}}); got != SurfaceGlass {
		t.Fatalf("no spec: %q", got)
	}
}

func TestSurfaceNoRendererFlagFallsBack(t *testing.T) {
	s := testSpec()
	// Molten window open, telemetry off: its renderer lacks the marker.
	children := []string{plainRenderer, gpu}
	r := HasRenderer(s, children)
	if r {
		t.Fatal("marker found in a renderer without it")
	}
	if got := Detect(s, Signals{Renderer: r, Log: LogHint{Verdict: VerdictMolten, Current: true}}); got != SurfaceMoltenHint {
		t.Fatalf("current log says Molten: %q", got)
	}
	if got := Detect(s, Signals{Renderer: r}); got != SurfaceUnknown {
		t.Fatalf("no log: %q (must never fall to glass)", got)
	}
}

func TestSurfaceStoppingMolten(t *testing.T) {
	s := testSpec()
	logs := t.TempDir()
	start := time.Date(2026, 12, 2, 12, 0, 30, 0, time.Local)
	dir := writeLogDir(t, logs, start, ""+
		stamp+" [info] [FakeAgents] Window opens Fake: the mode picks it\n"+
		stamp+" [info] something else\n"+
		stamp+" [info] [FakeAgents] Stopping Fake: the mode no longer picks it\n")
	hint := ReadHint(s, logs, start, true)
	if hint.Verdict != VerdictStopping || !hint.Current {
		t.Fatalf("hint %+v (dir %s)", hint, dir)
	}
	// renderer gone, no Glass window yet
	if got := Detect(s, Signals{Log: hint}); got != SurfaceGlassHint {
		t.Fatalf("after stopping: %q", got)
	}
	// the built-in window's bridge connects
	if got := Detect(s, Signals{Glass: true, Log: hint}); got != SurfaceGlass {
		t.Fatalf("after the Glass window connects: %q", got)
	}
	if ok, reason := (Admission{Enabled: true, Seen: Recognize(s, Signals{Log: hint}), DaemonOK: true}).Check(); ok || reason != ReasonSurface {
		t.Fatalf("glass? must not admit Molten writes: %v %q", ok, reason)
	}
}

func TestRendererNeedsRendererType(t *testing.T) {
	s := testSpec()
	for _, cmd := range []string{
		`/bin/rg -- --fake-agents-renderer src`,
		`/Apps/Fake Helper (GPU) --type=gpu-process --fake-agents-renderer`,
		`/Apps/Fake Helper (Renderer) --type=renderer -- --fake-agents-renderer`,
		`"C:\Fake\Fake.exe" --type=renderer "--title=a --fake-agents-renderer"`,
		`/Apps/Fake Helper (Renderer) --type=renderer --title=--fake-agents-renderer`,
		`/Apps/Fake Helper (Renderer) --type=renderer --fake-agents-rendererX`,
		`/Apps/Fake Helper (Renderer) --type=rendererish --fake-agents-renderer`,
		`/usr/bin/grep --type=renderer x -- --fake-agents-renderer`,
	} {
		if HasRenderer(s, []string{cmd}) {
			t.Errorf("counted as a Molten renderer: %q", cmd)
		}
	}
	// the type and the marker must be on the same command line
	if HasRenderer(s, []string{plainRenderer, `/bin/echo --fake-agents-renderer`}) {
		t.Error("type and marker from two processes")
	}
	for _, cmd := range []string{
		`"C:\Program Files\Fake\Fake.exe" --type=renderer --fake-agents-renderer --lang=en`,
		`"C:\Program Files\Fake\Fake.exe" "--type=renderer" "--fake-agents-renderer"`,
	} {
		if !HasRenderer(s, []string{cmd}) {
			t.Errorf("renderer missed: %q", cmd)
		}
	}
}
