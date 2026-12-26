package molten

import (
	"testing"
	"time"
)

func TestWritableMoltenHintCurrentMain(t *testing.T) {
	s := testSpec()
	logs := t.TempDir()
	start := time.Date(2026, 12, 2, 9, 30, 0, 0, time.Local)
	writeLogDir(t, logs, start.Add(-3*time.Hour), stamp+" [info] [FakeAgents] Window opens the stock window: old run\n")
	writeLogDir(t, logs, start.Add(time.Second), stamp+" [info] [FakeAgents] Window opens Fake: the mode picks it\n")
	hint := ReadHint(s, logs, start, true)
	if hint != (LogHint{Verdict: VerdictMolten, Current: true}) {
		t.Fatalf("hint %+v", hint)
	}
	seen := Recognize(s, Signals{Log: hint})
	if seen.Surface() != SurfaceMoltenHint || seen.Log() != hint {
		t.Fatalf("recognition %q %+v", seen.Surface(), seen.Log())
	}
	if ok, reason := (Admission{Enabled: true, Seen: seen, DaemonOK: true}).Check(); !ok || reason != "" {
		t.Fatalf("molten? from the running main process must admit writes: %v %q", ok, reason)
	}
	if ok, _ := (Admission{Enabled: true, Seen: Recognize(s, Signals{Renderer: true}), DaemonOK: true}).Check(); !ok {
		t.Fatal("molten with a checked daemon must admit writes")
	}
}

func TestWritableStaleLogReadOnly(t *testing.T) {
	s := testSpec()
	logs := t.TempDir()
	start := time.Date(2026, 12, 2, 9, 30, 0, 0, time.Local)
	writeLogDir(t, logs, start, stamp+" [info] [FakeAgents] Window opens Fake: the mode picks it\n")
	// Cursor has quit; the daemon is still up
	hint := ReadHint(s, logs, time.Time{}, false)
	if hint != (LogHint{Verdict: VerdictMolten, Current: false}) {
		t.Fatalf("hint %+v", hint)
	}
	seen := Recognize(s, Signals{Log: hint})
	if seen.Surface() != SurfaceMoltenHint {
		t.Fatalf("surface %q", seen.Surface())
	}
	if ok, reason := (Admission{Enabled: true, Seen: seen, DaemonOK: true}).Check(); ok || reason != ReasonStaleLog {
		t.Fatalf("an old log must leave Molten read-only: %v %q", ok, reason)
	}
}

func TestAdmissionReasonOrder(t *testing.T) {
	s := testSpec()
	molten := Recognize(s, Signals{Renderer: true})
	stale := Recognize(s, Signals{Log: LogHint{Verdict: VerdictMolten}})
	cases := []struct {
		name string
		a    Admission
		want Reason
	}{
		{"off", Admission{Seen: molten, DaemonOK: true}, ReasonOff},
		{"no spec", Admission{Enabled: true, Seen: Recognize(nil, Signals{Renderer: true}), DaemonOK: true}, ReasonNoSpec},
		{"never recognised", Admission{Enabled: true, DaemonOK: true}, ReasonNoSpec},
		{"glass", Admission{Enabled: true, Seen: Recognize(s, Signals{Glass: true}), DaemonOK: true}, ReasonSurface},
		{"glass?", Admission{Enabled: true, Seen: Recognize(s, Signals{Log: LogHint{Verdict: VerdictStopping, Current: true}}), DaemonOK: true}, ReasonSurface},
		{"unknown", Admission{Enabled: true, Seen: Recognize(s, Signals{}), DaemonOK: true}, ReasonSurface},
		{"stale before daemon", Admission{Enabled: true, Seen: stale}, ReasonStaleLog},
		{"daemon unchecked", Admission{Enabled: true, Seen: molten}, ReasonDaemonMissing},
		{"peer", Admission{Enabled: true, Seen: molten, DaemonReason: ReasonPeer}, ReasonPeer},
		{"handshake", Admission{Enabled: true, Seen: molten, DaemonReason: ReasonHandshake}, ReasonHandshake},
		{"version", Admission{Enabled: true, Seen: molten, DaemonReason: ReasonVersion}, ReasonVersion},
		{"daemon ok but reason set", Admission{Enabled: true, Seen: molten, DaemonOK: true, DaemonReason: ReasonPeer}, ReasonPeer},
	}
	for _, c := range cases {
		ok, reason := c.a.Check()
		if ok || reason != c.want {
			t.Errorf("%s: %v %q, want %q", c.name, ok, reason, c.want)
		}
	}
	if ok, reason := (Admission{Enabled: true, Seen: molten, DaemonOK: true}).Check(); !ok || reason != "" {
		t.Fatalf("good: %v %q", ok, reason)
	}
}

// The surface and the log hint come from one recognition: a molten? that
// was recognised from an old log stays stale whatever the caller holds.
func TestAdmissionUsesOneRecognition(t *testing.T) {
	s := testSpec()
	seen := Recognize(s, Signals{Log: LogHint{Verdict: VerdictMolten, Current: true}})
	if seen.Spec() != s {
		t.Fatal("the recognition keeps its spec")
	}
	// the renderer outranks the log: the hint is still the one seen
	r := Recognize(s, Signals{Renderer: true, Log: LogHint{Verdict: VerdictBuiltin}})
	if r.Surface() != SurfaceMolten || r.Log().Verdict != VerdictBuiltin {
		t.Fatalf("%q %+v", r.Surface(), r.Log())
	}
	var zero Recognition
	if zero.Surface() != "" || zero.Spec() != nil {
		t.Fatal("a zero recognition says nothing")
	}
}
