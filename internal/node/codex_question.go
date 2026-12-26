package node

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"
)

type codexQuestion struct {
	Prompt  string      `json:"prompt"`
	Other   bool        `json:"other"`
	Multi   bool        `json:"isMultiSelect,omitempty"`
	Options []AskOption `json:"options"`
	key     string
	labels  map[string]string
}

type codexFormAnswer struct {
	IDs  []string `json:"option_ids"`
	Text string   `json:"text"`
}

// Wire IDs belong to the app-server. Give the page short, local option
// IDs and keep the exact labels for its JSON-RPC result on the node.
func codexQuestionCard(thread string, raw json.RawMessage) (codexAskCard, bool) {
	var wire struct {
		Thread    string `json:"threadId"`
		Turn      string `json:"turnId"`
		Item      string `json:"itemId"`
		Questions []struct {
			ID       string `json:"id"`
			Header   string `json:"header"`
			Question string `json:"question"`
			Secret   bool   `json:"isSecret"`
			Other    bool   `json:"isOther"`
			Options  []struct {
				Label       string `json:"label"`
				Description string `json:"description"`
			} `json:"options"`
		} `json:"questions"`
	}
	if len(raw) > 2*maxAskForm || !utf8.Valid(raw) || json.Unmarshal(raw, &wire) != nil || wire.Thread != thread ||
		!askID(wire.Turn) || !askID(wire.Item) || len(wire.Questions) == 0 || len(wire.Questions) > maxAskQuestions {
		return codexAskCard{}, false
	}
	// A new client-facing ID per occurrence prevents stale submissions
	// from matching a later turn that reused a tool call ID.
	card := codexAskCard{ToolCallID: newAskID(hostCodex), Kind: "question", Title: "Codex 提问"}
	seen := make(map[string]bool)
	for _, q := range wire.Questions {
		if q.Secret || !askID(q.ID) || seen[q.ID] || strings.TrimSpace(q.Question) == "" || len(q.Options) > maxAskOptions {
			return codexAskCard{}, false
		}
		seen[q.ID] = true
		field := codexQuestion{key: q.ID, Prompt: escapeAskControls(q.Question), Other: q.Other || len(q.Options) == 0, labels: map[string]string{}}
		if q.Header != "" && q.Header != q.Question {
			field.Prompt = escapeAskControls(q.Header) + " · " + field.Prompt
		}
		for i, o := range q.Options {
			if strings.TrimSpace(o.Label) == "" {
				return codexAskCard{}, false
			}
			id := strconv.Itoa(i + 1)
			field.labels[id] = o.Label
			label := escapeAskControls(o.Label)
			if o.Description != "" {
				label += " — " + escapeAskControls(o.Description)
			}
			field.Options = append(field.Options, AskOption{ID: id, Label: label})
		}
		card.Questions = append(card.Questions, field)
	}
	b, err := json.Marshal(card)
	return card, err == nil && len(b) <= maxAskForm
}

func (p *codexPending) questionResult(given []codexFormAnswer) (any, bool) {
	if len(given) == 0 || len(given) != len(p.card.Questions) {
		return nil, false
	}
	result := map[string]any{}
	budget := maxAskAnswer
	for i, q := range p.card.Questions {
		a := given[i]
		var answer string
		switch {
		case len(a.IDs) == 1 && a.Text == "":
			answer = q.labels[a.IDs[0]]
		case len(a.IDs) == 0 && q.Other && !strings.ContainsRune(a.Text, 0):
			answer = strings.TrimSpace(a.Text)
		}
		budget -= len(answer)
		if answer == "" || budget < 0 {
			return nil, false
		}
		result[q.key] = map[string]any{"answers": []string{answer}}
	}
	return map[string]any{"answers": result}, true
}
