package codex

import (
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

// Codex writes rich parts of a reply inline as private-use markup:
// U+E200 name (U+E202 argument)* U+E201. "cite" names web sources by
// reference id; the response item of the same message carries them as
// url_citation annotations whose range covers the markup. "visualize"
// names a page Codex drew on this computer.
const (
	markOpen  = '\uE200'
	markClose = '\uE201'
	markSep   = '\uE202'
)

// maxCites bounds the references a rollout keeps for its replies.
const maxCites = 512

// citeLink is one web source a reply cites.
type citeLink struct {
	Title string
	URL   string
}

type annotation struct {
	Type  string `json:"type"`
	Start int    `json:"start_index"`
	End   int    `json:"end_index"`
	Title string `json:"title"`
	URL   string `json:"url"`
}

// citations reads the url_citation annotations of a message's output text
// and keys each covered markup run by its exact text. Annotation indexes are
// taken as code points or, failing that, UTF-16 units.
func citations(text string, raw json.RawMessage, into map[string][]citeLink) {
	var anns []annotation
	if len(raw) == 0 || json.Unmarshal(raw, &anns) != nil || !strings.ContainsRune(text, markOpen) {
		return
	}
	for _, m := range markups(text) {
		if !strings.HasPrefix(m.body, "cite") {
			continue
		}
		var links []citeLink
		for _, a := range anns {
			if a.Type != "url_citation" || !webURL(a.URL) {
				continue
			}
			if !overlaps(a.Start, a.End, m.cp0, m.cp1) && !overlaps(a.Start, a.End, m.u0, m.u1) {
				continue
			}
			if !containsURL(links, a.URL) {
				links = append(links, citeLink{Title: a.Title, URL: a.URL})
			}
		}
		if len(links) > 0 && (len(into) < maxCites || into[m.raw] != nil) {
			into[m.raw] = links
		}
	}
}

type markup struct {
	raw, body        string // body is the run without its open and close marks
	b0, b1           int    // byte range
	cp0, cp1, u0, u1 int    // code point and UTF-16 range
}

// markups finds the closed markup runs of text in order.
func markups(text string) []markup {
	var out []markup
	cp, u := 0, 0
	open := -1
	var ocp, ou int
	for i, r := range text {
		switch r {
		case markOpen:
			open, ocp, ou = i, cp, u
		case markClose:
			if open >= 0 {
				end := i + utf8.RuneLen(r)
				out = append(out, markup{raw: text[open:end], body: text[open+utf8.RuneLen(markOpen) : i], b0: open, b1: end, cp0: ocp, cp1: cp + 1, u0: ou, u1: u + 1})
				open = -1
			}
		}
		cp++
		u += utf16.RuneLen(r)
	}
	return out
}

func overlaps(a0, a1, b0, b1 int) bool { return a0 < b1 && b0 < a1 }

func containsURL(links []citeLink, u string) bool {
	for _, l := range links {
		if l.URL == u {
			return true
		}
	}
	return false
}

func webURL(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

// renderMarkup turns a reply's markup into the page's Markdown: a citation
// becomes links to its sources, a drawn page a link to its file; anything
// unknown, unresolved or left open is dropped.
func renderMarkup(text string, cites map[string][]citeLink) string {
	if !hasMarkup(text) {
		return text
	}
	var b strings.Builder
	last := 0
	for _, m := range markups(text) {
		b.WriteString(text[last:m.b0])
		last = m.b1
		name, args, _ := strings.Cut(m.body, string(markSep))
		switch name {
		case "cite":
			for _, l := range cites[m.raw] {
				b.WriteString(" [" + linkText(l.Title, l.URL) + "](" + linkTarget(l.URL) + ")")
			}
		case "visualize":
			var v struct {
				Path string `json:"path"`
			}
			if json.Unmarshal([]byte(args), &v) == nil && filepath.IsAbs(v.Path) {
				b.WriteString("[" + linkText(filepath.Base(v.Path), "") + "](" + linkTarget(v.Path) + ")")
			}
		}
	}
	b.WriteString(text[last:])
	return strings.Map(func(r rune) rune {
		if r == markOpen || r == markClose || r == markSep {
			return -1
		}
		return r
	}, b.String())
}

// linkText is a link label the page's Markdown keeps whole: one line, no
// brackets, at most 48 characters; the host stands in for a missing title.
func linkText(title, fallback string) string {
	t := strings.Join(strings.Fields(strings.NewReplacer("[", "(", "]", ")").Replace(title)), " ")
	if t == "" {
		if u, err := url.Parse(fallback); err == nil {
			t = u.Host
		}
	}
	if r := []rune(t); len(r) > 48 {
		t = string(r[:47]) + "…"
	}
	return t
}

// linkTarget escapes what would end a Markdown link target early.
func linkTarget(s string) string {
	return strings.NewReplacer(" ", "%20", "(", "%28", ")", "%29", "[", "%5B", "]", "%5D", "\n", "", "\t", "%09").Replace(s)
}
