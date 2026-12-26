package db

import (
	"encoding/json"
	"strings"
)

// Bounds of an answered ask_question record, the same numbers the live card
// uses (internal/node/cursorask.go and the Glass script). A record past them
// is oversize: the id only, no question text and no answer text.
const (
	askToolName     = "ask_question"
	askOtherID      = "__freeform_other__"
	maxAskQuestions = 128
	maxAskOptions   = 256
	maxAskForm      = 96 << 10 // UTF-8 bytes of title, prompts, labels and the chosen answers
	maxAskParams    = 512 << 10
)

var askOver = map[string]bool{
	"completed": true, "success": true, "error": true, "failed": true,
	"cancelled": true, "canceled": true, "aborted": true, "rejected": true,
	"submitted": true, "skipped": true,
}

// rawTool is the subset of toolFormerData decodeAsk reads.
type rawTool struct {
	Name           string          `json:"name"`
	Params         json.RawMessage `json:"params"`
	Status         string          `json:"status"`
	ToolCallID     string          `json:"toolCallId"`
	UserDecision   string          `json:"userDecision"`
	Result         json.RawMessage `json:"result"`
	AdditionalData json.RawMessage `json:"additionalData"`
}

func paramsText(raw json.RawMessage) string {
	b := paramsBytes(raw)
	if b == nil {
		return ""
	}
	return string(b)
}

func paramsBytes(raw json.RawMessage) []byte {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) != nil {
			return nil
		}
		return []byte(s)
	}
	if raw[0] == '{' || raw[0] == '[' {
		return raw
	}
	return nil
}

func jsonMap(raw json.RawMessage) map[string]any {
	b := paramsBytes(raw)
	if b == nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) != nil {
		return nil
	}
	return m
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asStrings(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		var out []string
		for _, e := range x {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func askStatus(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

func askPending(t *rawTool, extra map[string]any) bool {
	if askStatus(asString(extra["status"])) == "pending" {
		return true
	}
	st := askStatus(t.Status)
	if st == "pending" || st == "in_progress" || st == "running" {
		return true
	}
	return false
}

func askFinished(t *rawTool, extra map[string]any) bool {
	if askPending(t, extra) {
		return false
	}
	if askOver[askStatus(t.Status)] {
		return true
	}
	if askOver[askStatus(asString(extra["status"]))] {
		return true
	}
	if askStatus(t.UserDecision) != "" {
		return true
	}
	return false
}

// decodeAsk turns a finished ask_question toolFormerData into an AskRecord.
// Anything missing or of another type falls back to a plain tool row (nil).
func decodeAsk(t *rawTool) (ask *AskRecord) {
	defer func() {
		if recover() != nil {
			ask = nil
		}
	}()
	if t == nil || t.Name != askToolName {
		return nil
	}
	over := func() *AskRecord {
		return &AskRecord{ID: t.ToolCallID, Questions: []AskAnswered{}, Oversize: true}
	}
	// A blob this large is not parsed. A finished ask then carries no text;
	// one that is still pending stays a plain tool row.
	if len(t.Params) > maxAskParams {
		if !askFinished(t, nil) {
			return nil
		}
		return over()
	}
	paramRaw := paramsBytes(t.Params)
	if len(paramRaw) > maxAskParams {
		if !askFinished(t, nil) {
			return nil
		}
		return over()
	}
	// additionalData can say the form is still pending. Unreadable, it is not
	// turned into an answered card.
	if len(t.AdditionalData) > maxAskParams {
		return nil
	}
	extra := map[string]any{}
	if m := jsonMap(t.AdditionalData); m != nil {
		extra = m
	}
	if !askFinished(t, extra) {
		return nil
	}
	if len(t.Result) > maxAskParams {
		return over()
	}
	skipped := askStatus(t.UserDecision) == "rejected"
	params := jsonMap(t.Params)
	result := jsonMap(t.Result)
	questions, labels, tooBig := askQuestions(params)
	if tooBig {
		return over()
	}
	chosen, others := askChoices(result, extra, questions)
	if !skipped && len(chosen) == 0 && len(others) == 0 {
		skipped = true
	}
	if len(questions) == 0 {
		return nil
	}
	rec := &AskRecord{ID: t.ToolCallID, Questions: []AskAnswered{}, Skipped: skipped}
	n := 0
	if title := asString(params["title"]); title != "" {
		rec.Title = title
		n += len(title)
	}
	for _, q := range questions {
		item := AskAnswered{Prompt: q.prompt}
		n += len(q.prompt)
		if !skipped {
			sel := chosen[q.id]
			lab := labels[q.id]
			for _, id := range q.optionIDs {
				if id == askOtherID || sel == nil || !sel[id] {
					continue
				}
				item.Answers = append(item.Answers, lab[id])
				n += len(lab[id])
			}
			if text := others[q.id]; text != "" {
				item.Other = text
				n += len(text)
			}
		}
		if n > maxAskForm {
			return over()
		}
		rec.Questions = append(rec.Questions, item)
	}
	return rec
}

type askQ struct {
	id        string
	prompt    string
	optionIDs []string
}

func askQuestions(params map[string]any) ([]askQ, map[string]map[string]string, bool) {
	if params == nil {
		return nil, nil, false
	}
	raw, ok := params["questions"].([]any)
	if !ok {
		return nil, nil, false
	}
	var out []askQ
	labels := map[string]map[string]string{}
	for _, item := range raw {
		q := asMap(item)
		id := asString(q["id"])
		if id == "" {
			continue
		}
		one := askQ{id: id, prompt: asString(q["prompt"])}
		lab := map[string]string{}
		opts, _ := q["options"].([]any)
		n := 0
		for _, o := range opts {
			om := asMap(o)
			oid := asString(om["id"])
			if oid == "" || oid == askOtherID {
				continue
			}
			n++
			if n > maxAskOptions {
				return nil, nil, true
			}
			one.optionIDs = append(one.optionIDs, oid)
			lab[oid] = asString(om["label"])
		}
		labels[id] = lab
		out = append(out, one)
		if len(out) > maxAskQuestions {
			return nil, nil, true
		}
	}
	return out, labels, false
}

// askChoices prefers result.answers; currentSelections / freeformTexts only
// when additionalData.status is submitted. Unknown option ids are dropped.
func askChoices(result, extra map[string]any, questions []askQ) (map[string]map[string]bool, map[string]string) {
	chosen := map[string]map[string]bool{}
	others := map[string]string{}
	mark := func(qid, oid string) {
		if chosen[qid] == nil {
			chosen[qid] = map[string]bool{}
		}
		chosen[qid][oid] = true
	}
	if answers, ok := result["answers"].([]any); ok {
		known := map[string]bool{}
		for _, q := range questions {
			known[q.id] = true
		}
		for _, item := range answers {
			a := asMap(item)
			qid := asString(a["questionId"])
			if qid == "" || (len(known) > 0 && !known[qid]) {
				continue
			}
			for _, oid := range asStrings(a["selectedOptionIds"]) {
				if oid == "" || oid == askOtherID {
					continue
				}
				mark(qid, oid)
			}
			if text := asString(a["freeformText"]); text != "" {
				others[qid] = text
			}
		}
		return chosen, others
	}
	if askStatus(asString(extra["status"])) != "submitted" {
		return chosen, others
	}
	sels := asMap(extra["currentSelections"])
	texts := asMap(extra["freeformTexts"])
	for _, q := range questions {
		for _, oid := range asStrings(sels[q.id]) {
			if oid == "" || oid == askOtherID {
				continue
			}
			mark(q.id, oid)
		}
		if text := asString(texts[q.id]); text != "" {
			others[q.id] = text
		}
	}
	return chosen, others
}
