package shortcode

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// defaultEffortParam is the parameter id used when a catalog row names
// efforts but does not name the parameter. Cursor's id is effort, except
// where the row says otherwise (Grok 4.7 says reasoning_effort).
const defaultEffortParam = "effort"

// Result is Resolve's decision. When Applies is false, Text is the input
// unchanged and the choice fields are empty. When Applies is true, Text
// has the code token and one following whitespace run removed, Model is
// the catalog id, Effort is the effort value, EffortParam is that value's
// parameter id, and Fast is set when the choice names fast (false when
// the code has no f and the model offers fast).
type Result struct {
	Applies     bool
	Text        string
	Model       string
	Effort      string
	EffortParam string
	Fast        *bool
}

// Choice is the object the phone picker stores on a send: model, plus
// effort and fast only when this result names them. A false Fast is
// present. A nil Fast is omitted.
type Choice struct {
	Model  string `json:"model,omitempty"`
	Effort string `json:"effort,omitempty"`
	Fast   *bool  `json:"fast,omitempty"`
}

// Choice returns the picker object. ok is Applies.
func (r Result) Choice() (Choice, bool) {
	if !r.Applies {
		return Choice{}, false
	}
	return Choice{Model: r.Model, Effort: r.Effort, Fast: r.Fast}, true
}

// Model is one catalog row. It accepts the node cursor.models shape
// (efforts, default_effort, fast) and the raw catalog shape
// (efforts_non_max, effort_param, fast_non_max), plus the picker's
// camelCase names (label, defaultEffort, effortParam). default_fast is
// not read: a code with no f turns fast off when the model offers it.
type Model struct {
	ID                string
	Display           string
	Efforts           []string
	DefaultEffort     string
	EffortParam       string
	Fast              bool
	MaxOnly           bool
	NeedsConfirmation bool
	Hidden            bool
}

// Resolve matches the shortcode in text to catalog. A code that is not in
// the catalog, or that names an effort or fast bit the row does not offer,
// does not apply and Text is text. catalog entries the picker will not
// choose (hidden, max-only, needs confirmation) are not matches. Two rows
// that normalize to the same family and version digits are not a match.
func Resolve(text string, catalog []Model) Result {
	out := Result{Text: text}
	t := snapshot()
	if t == nil {
		return out
	}
	code, start, end, ok := t.parseAt(text)
	if !ok {
		return out
	}
	m, ok := t.lookup(catalog, code.Family, code.Version)
	if !ok {
		return out
	}
	var effort string
	if code.Effort != "" {
		if !slices.Contains(m.Efforts, code.Effort) {
			return out
		}
		effort = code.Effort
	} else if m.DefaultEffort != "" {
		if len(m.Efforts) > 0 && !slices.Contains(m.Efforts, m.DefaultEffort) {
			return out
		}
		effort = m.DefaultEffort
	}
	if code.Fast && !m.Fast {
		return out
	}
	param := ""
	if effort != "" {
		param = m.EffortParam
		if param == "" {
			param = defaultEffortParam
		}
	}
	var fast *bool
	if m.Fast {
		v := code.Fast
		fast = &v
	}
	return Result{
		Applies: true, Text: strip(text, start, end),
		Model: m.ID, Effort: effort, EffortParam: param, Fast: fast,
	}
}

func (m *Model) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return fmt.Errorf("shortcode: model: %w", err)
	}
	*m = Model{}
	m.ID = jsonString(raw, "id")
	m.Display = jsonString(raw, "display")
	if m.Display == "" {
		m.Display = jsonString(raw, "label")
	}
	m.Efforts = jsonStrings(raw, "efforts")
	if len(m.Efforts) == 0 {
		m.Efforts = jsonStrings(raw, "efforts_non_max")
	}
	m.DefaultEffort = jsonString(raw, "default_effort")
	if m.DefaultEffort == "" {
		m.DefaultEffort = jsonString(raw, "defaultEffort")
	}
	m.EffortParam = jsonString(raw, "effort_param")
	if m.EffortParam == "" {
		m.EffortParam = jsonString(raw, "effortParam")
	}
	if b, ok := jsonBool(raw, "fast"); ok {
		m.Fast = b
	} else if b, ok := jsonBool(raw, "fast_non_max"); ok {
		m.Fast = b
	}
	m.MaxOnly = jsonBoolMust(raw, "max_only") || jsonBoolMust(raw, "maxOnly")
	m.NeedsConfirmation = jsonBoolMust(raw, "needs_confirmation") || jsonBoolMust(raw, "needsConfirmation")
	m.Hidden = jsonBoolMust(raw, "hidden")
	if m.Efforts == nil {
		m.Efforts = []string{}
	}
	return nil
}

func jsonString(raw map[string]json.RawMessage, key string) string {
	v, ok := raw[key]
	if !ok || string(v) == "null" {
		return ""
	}
	var s string
	if err := json.Unmarshal(v, &s); err != nil {
		return ""
	}
	return s
}

func jsonStrings(raw map[string]json.RawMessage, key string) []string {
	v, ok := raw[key]
	if !ok || string(v) == "null" {
		return nil
	}
	var s []string
	if err := json.Unmarshal(v, &s); err != nil {
		return nil
	}
	return s
}

func jsonBool(raw map[string]json.RawMessage, key string) (bool, bool) {
	v, ok := raw[key]
	if !ok || string(v) == "null" {
		return false, false
	}
	var b bool
	if err := json.Unmarshal(v, &b); err != nil {
		return false, false
	}
	return b, true
}

func jsonBoolMust(raw map[string]json.RawMessage, key string) bool {
	b, _ := jsonBool(raw, key)
	return b
}

type identStatus int

const (
	identNone identStatus = iota
	identJunk
	identMatch
)

type ident struct {
	family string
	digits string
	status identStatus
}

// hyphenVersion turns a single major-minor hyphen (claude-opus-5-5) into
// a dot (5.5). A longer digit run such as a date is left alone.
var hyphenVersion = regexp.MustCompile(`(^|[^0-9])(\d{1,2})-(\d{1,2})([^0-9]|$)`)

func (t *table) lookup(models []Model, family, digits string) (Model, bool) {
	var found Model
	n := 0
	for _, m := range models {
		if m.ID == "" || m.Hidden || m.MaxOnly || m.NeedsConfirmation {
			continue
		}
		hit, ok := t.modelIdent(m)
		if !ok || hit.family != family || hit.digits != digits {
			continue
		}
		n++
		found = m
	}
	if n != 1 {
		return Model{}, false
	}
	return found, true
}

// modelIdent reads the id. A clean id wins. An id that looked like a
// versioned model and did not normalize (a composite slug, a date suffix)
// does not fall through to the display name. The display is used when the
// id has no version.
func (t *table) modelIdent(m Model) (ident, bool) {
	id := t.identify(m.ID)
	switch id.status {
	case identMatch:
		return id, true
	case identJunk:
		return ident{}, false
	default:
		display := t.identify(m.Display)
		if display.status != identMatch {
			return ident{}, false
		}
		return display, true
	}
}

func (t *table) identify(s string) ident {
	toks := tokenize(s)
	var vers []int
	longDigit := false
	for i, tok := range toks {
		if _, ok := versionDigits(tok); ok {
			vers = append(vers, i)
			continue
		}
		if allDigits(tok) {
			longDigit = true
		}
	}
	if longDigit || len(vers) > 1 {
		return ident{status: identJunk}
	}
	if len(vers) == 0 {
		return ident{status: identNone}
	}
	vi := vers[0]
	digits, _ := versionDigits(toks[vi])
	words := map[string]struct{}{}
	for i, tok := range toks {
		if i == vi {
			continue
		}
		words[tok] = struct{}{}
	}
	before := ""
	if vi > 0 {
		before = toks[vi-1]
	}
	var hits []family
	for _, f := range t.families {
		if !hasAll(words, f.Match) || hasAny(words, f.Exclude) {
			continue
		}
		hits = append(hits, f)
	}
	if len(hits) == 0 {
		return ident{status: identNone}
	}
	best, ok := pickFamily(hits)
	if !ok {
		return ident{status: identJunk}
	}
	used := map[string]struct{}{}
	for _, w := range best.Match {
		used[w] = struct{}{}
	}
	for w := range words {
		if _, ok := used[w]; ok || slices.Contains(t.ignore, w) {
			continue
		}
		if w == before && slices.Contains(best.VersionPrefix, w) {
			continue
		}
		return ident{status: identJunk}
	}
	return ident{family: best.Code, digits: digits, status: identMatch}
}

func pickFamily(hits []family) (family, bool) {
	best := hits[0]
	ties := 1
	for _, f := range hits[1:] {
		switch compareFamily(f, best) {
		case 1:
			best = f
			ties = 1
		case 0:
			ties++
		}
	}
	if ties > 1 {
		return family{}, false
	}
	return best, true
}

// compareFamily is positive when a is more specific: more match words,
// then a longer family code.
func compareFamily(a, b family) int {
	if len(a.Match) != len(b.Match) {
		if len(a.Match) > len(b.Match) {
			return 1
		}
		return -1
	}
	if len(a.Code) != len(b.Code) {
		if len(a.Code) > len(b.Code) {
			return 1
		}
		return -1
	}
	return 0
}

func tokenize(s string) []string {
	s = hyphenVersion.ReplaceAllString(strings.ToLower(s), "${1}${2}.${3}${4}")
	var out []string
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c >= '0' && c <= '9':
			j := i
			for j < len(s) && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if j < len(s) && s[j] == '.' && j+1 < len(s) && s[j+1] >= '0' && s[j+1] <= '9' {
				j++
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
			}
			out = append(out, s[i:j])
			i = j
		case c >= 'a' && c <= 'z':
			j := i
			for j < len(s) && s[j] >= 'a' && s[j] <= 'z' {
				j++
			}
			out = append(out, s[i:j])
			i = j
		default:
			i++
		}
	}
	return out
}

// versionDigits accepts one or two components of one or two digits each
// (4, 4.7, 5.5, 1.0) and returns them with the dot removed. 1.0 and 10
// are the same digit string. A date-length number is not a version.
func versionDigits(tok string) (string, bool) {
	parts := strings.Split(tok, ".")
	if len(parts) == 0 || len(parts) > 2 {
		return "", false
	}
	for _, p := range parts {
		if len(p) < 1 || len(p) > 2 || !allDigits(p) {
			return "", false
		}
	}
	return strings.ReplaceAll(tok, ".", ""), true
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasAll(words map[string]struct{}, need []string) bool {
	for _, n := range need {
		if _, ok := words[n]; !ok {
			return false
		}
	}
	return true
}

func hasAny(words map[string]struct{}, bad []string) bool {
	for _, n := range bad {
		if _, ok := words[n]; ok {
			return true
		}
	}
	return false
}
