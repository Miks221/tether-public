package db

import (
	"encoding/json"
	"regexp"
	"strings"
)

// MaxPromptContext caps the context part of a user bubble (see splitPrompt).
const MaxPromptContext = 4 << 10

// Answer is one question of an agent's form and what the person chose, as
// Cursor writes the reply into the user message that answers the form.
type Answer struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

const (
	replyTag       = "send_user_message_question_reply"
	maxAnswers     = 8
	maxAnswerText  = 1 << 10
	answerJoinWord = "、"
)

// contextTags are the blocks Cursor and its hooks put around a user message:
// the time, a background task's notice, reminders, attached material. They
// are not what the person typed.
var contextTags = map[string]bool{
	"timestamp": true, "system_notification": true, "system_reminder": true, "system-communication": true,
	"attached_files": true, "conversation_summary": true, "user_info": true, "hooks_context": true,
	"agent_transcripts": true, "manually_attached_skills": true, "open_and_recently_viewed_files": true,
	"git_status": true, "rules": true,
}

var openTag = regexp.MustCompile(`<([a-z][a-z0-9_-]*)>`)

var blankRun = regexp.MustCompile(`\n{3,}`)

// SplitUserText is a user message as the thread shows it: what the person
// typed, the context blocks around it (capped at MaxPromptContext), and the
// replies to an agent's questions. A conversation's bubbles and a cited
// agent's transcript go through it alike.
func SplitUserText(text string) (typed, context string, answers []Answer) {
	typed, context = splitPrompt(text)
	context, _ = clip(context, MaxPromptContext)
	typed, answers = takeAnswers(typed)
	return typed, context, answers
}

// splitPrompt separates a user bubble's text into what the person typed and
// the context blocks around it. A <user_query> block is the typed part,
// unless the turn is a background notice (a <system_notification> came with
// it): then Cursor wrote the query too and it goes with the context. Text
// outside every block is typed. Unknown tags stay in the typed text.
func splitPrompt(text string) (typed, context string) {
	var keep, ctx []string
	notice := strings.Contains(text, "<system_notification>")
	var query []string
	rest := text
	for {
		m := openTag.FindStringSubmatchIndex(rest)
		if m == nil {
			break
		}
		tag := rest[m[2]:m[3]]
		if !contextTags[tag] && tag != "user_query" {
			keep = append(keep, rest[:m[1]])
			rest = rest[m[1]:]
			continue
		}
		end := strings.Index(rest[m[1]:], "</"+tag+">")
		if end < 0 {
			break // an unclosed block is left as it was
		}
		inner := rest[m[1] : m[1]+end]
		keep = append(keep, rest[:m[0]])
		if tag == "user_query" {
			query = append(query, inner)
		} else {
			ctx = append(ctx, strings.TrimSpace(inner))
		}
		rest = rest[m[1]+end+len("</"+tag+">"):]
	}
	keep = append(keep, rest)
	outside := strings.TrimSpace(strings.Join(keep, ""))
	if notice {
		ctx = append(ctx, query...)
	} else if len(query) > 0 {
		outside = strings.TrimSpace(strings.Join(append(query, outside), "\n\n"))
	}
	if len(ctx) == 0 && len(query) == 0 {
		return text, ""
	}
	typed = blankRun.ReplaceAllString(outside, "\n\n")
	context = blankRun.ReplaceAllString(strings.TrimSpace(strings.Join(ctx, "\n\n")), "\n\n")
	return typed, context
}

// takeAnswers lifts the replies to an agent's questions out of a user
// bubble's typed text. A reply block is a JSON list of question and answer;
// one that does not read as that stays in the text as it was.
func takeAnswers(text string) (string, []Answer) {
	open, end := "<"+replyTag+">", "</"+replyTag+">"
	var answers []Answer
	var keep []string
	rest := text
	for {
		i := strings.Index(rest, open)
		if i < 0 {
			break
		}
		j := strings.Index(rest[i+len(open):], end)
		if j < 0 {
			break
		}
		inner := rest[i+len(open) : i+len(open)+j]
		got, ok := parseAnswers(inner)
		if !ok {
			keep = append(keep, rest[:i+len(open)+j+len(end)])
		} else {
			keep = append(keep, rest[:i])
			for _, a := range got {
				if len(answers) < maxAnswers {
					answers = append(answers, a)
				}
			}
		}
		rest = rest[i+len(open)+j+len(end):]
	}
	if len(answers) == 0 {
		return text, nil
	}
	keep = append(keep, rest)
	return blankRun.ReplaceAllString(strings.TrimSpace(strings.Join(keep, "")), "\n\n"), answers
}

// parseAnswers reads one reply block. An answer is a string, or a list of
// strings when the question took several.
func parseAnswers(inner string) ([]Answer, bool) {
	var raw []struct {
		Question string          `json:"question"`
		Answer   json.RawMessage `json:"answer"`
	}
	if json.Unmarshal([]byte(strings.TrimSpace(inner)), &raw) != nil || len(raw) == 0 {
		return nil, false
	}
	out := make([]Answer, 0, len(raw))
	for _, r := range raw {
		var answer string
		if json.Unmarshal(r.Answer, &answer) != nil {
			var many []string
			if json.Unmarshal(r.Answer, &many) != nil {
				return nil, false
			}
			answer = strings.Join(many, answerJoinWord)
		}
		q, _ := clip(strings.TrimSpace(r.Question), maxAnswerText)
		a, _ := clip(strings.TrimSpace(answer), maxAnswerText)
		if q == "" && a == "" {
			continue
		}
		out = append(out, Answer{Question: q, Answer: a})
	}
	return out, len(out) > 0
}
