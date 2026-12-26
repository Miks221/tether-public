package moltendb

import (
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
)

func userLine(text string, at int64) (db.Bubble, bool) {
	l := db.Bubble{Role: "user", CreatedAt: at}
	typed, context, answers := userText(text)
	typed = strings.TrimSpace(typed)
	if typed == "" && context == "" && len(answers) == 0 {
		return db.Bubble{}, false
	}
	l.Text, l.Truncated = clip(typed, db.MaxBubbleText)
	l.Context, l.Answers = context, answers
	return l, true
}

const (
	attachedTag      = "attached_files"
	maxAttachedPaths = 64
	maxContextNames  = 16
	contextLabel     = "附带上下文："
)

var (
	openTag      = regexp.MustCompile(`<([a-z][a-z0-9_-]*)>`)
	attachedPath = regexp.MustCompile(`\bpath="([^"\r\n]{1,1000})"`)
)

// isContextTag reports whether db.SplitUserText takes a <tag> block for
// context around a message rather than what the person typed.
func isContextTag(tag string) bool {
	typed, context, _ := db.SplitUserText("<" + tag + ">x</" + tag + ">")
	return typed == "" && context == "x"
}

// userText splits a user message as db.SplitUserText does, but its context
// carries no block's contents (attached files, rules, status): only the
// paths of the attached files and the names of the other blocks. A context
// block left unclosed runs to the end of the message.
func userText(text string) (typed, context string, answers []db.Answer) {
	var paths, names []string
	isCtx := map[string]bool{}
	rest, pos := text, 0
	for {
		m := openTag.FindStringSubmatchIndex(text[pos:])
		if m == nil {
			break
		}
		start, open, tag := pos+m[0], pos+m[1], text[pos+m[2]:pos+m[3]]
		ctx, seen := isCtx[tag]
		if !seen {
			ctx = isContextTag(tag)
			isCtx[tag] = ctx
		}
		if !ctx {
			pos = open
			continue
		}
		end := strings.Index(text[open:], "</"+tag+">")
		body := text[open:]
		if end >= 0 {
			body = text[open : open+end]
		}
		if tag == attachedTag {
			for _, p := range attachedPath.FindAllStringSubmatch(body, -1) {
				if len(paths) < maxAttachedPaths && !slices.Contains(paths, p[1]) {
					paths = append(paths, p[1])
				}
			}
		} else if name := oneLine(tag); len(names) < maxContextNames && !slices.Contains(names, name) {
			names = append(names, name)
		}
		if end < 0 {
			rest = text[:start]
			break
		}
		pos = open + end + len("</"+tag+">")
	}
	typed, _, answers = db.SplitUserText(rest)
	lines := paths
	if len(names) > 0 {
		lines = append(lines, contextLabel+strings.Join(names, "、"))
	}
	context, _ = clip(strings.Join(lines, "\n"), db.MaxPromptContext)
	return typed, context, answers
}

// clip cuts s to at most max bytes on a rune boundary.
func clip(s string, max int) (string, bool) {
	if len(s) <= max {
		return s, false
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// oneLine is the first line of s squashed to a tool summary's length.
func oneLine(s string) string {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= hooks.MaxSummary {
		return s
	}
	return string([]rune(s)[:hooks.MaxSummary-1]) + "…"
}
