package molten

import (
	"regexp"
	"strings"
	"testing"
)

// testSpec is a synthetic spec: none of its values are Cursor's.
func testSpec() *Spec {
	return &Spec{
		RendererArgs: []string{"--fake-agents-renderer"},
		LogTag:       "[FakeAgents]",
		LogRules: []LogRule{
			{Verdict: VerdictMolten, Pattern: regexp.MustCompile(`^\S+ \S+ \[[a-z]+\] \[FakeAgents\] Window opens Fake: `)},
			{Verdict: VerdictBuiltin, Pattern: regexp.MustCompile(`^\S+ \S+ \[[a-z]+\] \[FakeAgents\] Window opens the stock window: `)},
			{Verdict: VerdictStopping, Pattern: regexp.MustCompile(`^\S+ \S+ \[[a-z]+\] \[FakeAgents\] Stopping Fake: `)},
			{Verdict: VerdictFailed, Pattern: regexp.MustCompile(`^\S+ \S+ \[[a-z]+\] \[FakeAgents\] Fake failed to start`)},
		},
		Root: testLayout(),
	}
}

func testLayout() RootLayout {
	return RootLayout{
		Base:              []string{".fk", "daemon"},
		DefaultDataFolder: ".fakeapp",
		Accept: []RootPrefix{
			{Parent: ".fk", Prefix: "daemon"},
			{Prefix: ".fake-glass"},
			{Prefix: ".fake-agents"},
		},
		Backends:    "backends",
		Sessions:    "convs",
		Socket:      "d.sock",
		PipePrefix:  "fake-pipe",
		PipeHashLen: 12,
	}
}

func TestSpecValidate(t *testing.T) {
	if err := testSpec().Validate(); err != nil {
		t.Fatalf("a complete spec: %v", err)
	}
	var nilSpec *Spec
	if nilSpec.Validate() == nil {
		t.Fatal("a nil spec must not validate")
	}
	for name, mutate := range map[string]func(*Spec){
		"no renderer args":   func(s *Spec) { s.RendererArgs = nil },
		"renderer arg shape": func(s *Spec) { s.RendererArgs = []string{"molten"} },
		"no tag":             func(s *Spec) { s.LogTag = "" },
		"missing verdict":    func(s *Spec) { s.LogRules = s.LogRules[:3] },
		"nil pattern":        func(s *Spec) { s.LogRules[0].Pattern = nil },
		"unanchored pattern": func(s *Spec) { s.LogRules[1].Pattern = regexp.MustCompile(`\[FakeAgents\] Window opens`) },
		"flagged unanchored": func(s *Spec) { s.LogRules[2].Pattern = regexp.MustCompile(`(?i)x^`) },
		"unknown verdict":    func(s *Spec) { s.LogRules[0].Verdict = "maybe" },
		"no base":            func(s *Spec) { s.Root.Base = nil },
		"no accept":          func(s *Spec) { s.Root.Accept = nil },
		"base not accepted":  func(s *Spec) { s.Root.Base = []string{".other", "daemon"} },
		"no socket":          func(s *Spec) { s.Root.Socket = "" },
		"socket with slash":  func(s *Spec) { s.Root.Socket = "a/b" },
		"no pipe prefix":     func(s *Spec) { s.Root.PipePrefix = "" },
		"hash length":        func(s *Spec) { s.Root.PipeHashLen = 65 },
		"no default folder":  func(s *Spec) { s.Root.DefaultDataFolder = "" },
		"no backends":        func(s *Spec) { s.Root.Backends = "" },
		"no sessions":        func(s *Spec) { s.Root.Sessions = "" },
		"sessions two segs":  func(s *Spec) { s.Root.Sessions = "a/b" },
		"sessions backslash": func(s *Spec) { s.Root.Sessions = `a\b` },
		"sessions dotdot":    func(s *Spec) { s.Root.Sessions = ".." },
	} {
		s := testSpec()
		mutate(s)
		if err := s.Validate(); err == nil {
			t.Errorf("%s: validated", name)
		}
	}
}

// The public shapes carry no Cursor value: they come from the per-version
// spec package.
func TestSpecShapeHasNoCursorStrings(t *testing.T) {
	for _, name := range []string{"spec.go", "detect.go", "admit.go", "logtail.go", "root.go", "pipename.go"} {
		src := readSource(t, name)
		for _, s := range []string{"MoltenAgentsWindow", "molten-crash-reports", "agent-host-daemon", ".molten-glass", ".cursor-agents", "grok-build-desktop", ".grok", "daemon.sock", "api2.cursor.sh"} {
			if strings.Contains(src, s) {
				t.Errorf("%s mentions %q", name, s)
			}
		}
	}
}
