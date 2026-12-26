package node

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/Miks221/tether-public/internal/claude"
	"github.com/Miks221/tether-public/internal/protocol"
)

type claudeAsk struct {
	card      codexAskCard
	requestID string
	input     json.RawMessage
}

type claudeDecision struct {
	ID      string            `json:"id"`
	Card    string            `json:"tool_call_id"`
	Option  string            `json:"option_id"`
	Answers []codexFormAnswer `json:"answers"`
	Dismiss bool              `json:"dismiss"`
}

func claudeCard(event claude.Event) *claudeAsk {
	request := event.Request
	var input map[string]json.RawMessage
	if !askID(request.Tool) || len(request.Input) > maxAskForm || json.Unmarshal(request.Input, &input) != nil || input == nil {
		return nil
	}
	card := codexAskCard{ToolCallID: newAskID(hostClaude), Kind: "permission", Title: "允许 Claude Code 使用这个工具？", Tool: escapeAskControls(request.Tool), Options: []codexAskOpt{codexOptOnce, codexOptNo}}
	switch request.Tool {
	case "ExitPlanMode", "EnterPlanMode", "PermissionRequest":
		return nil
	case "AskUserQuestion":
		var questions []struct {
			Question string
			Multi    bool `json:"multiSelect"`
			Options  []struct{ Label, Description string }
		}
		if json.Unmarshal(input["questions"], &questions) != nil || len(questions) == 0 || len(questions) > maxAskQuestions {
			return nil
		}
		card.Kind, card.Title, card.Options = "question", "Claude Code 提问", nil
		seen := map[string]bool{}
		for _, question := range questions {
			if strings.TrimSpace(question.Question) == "" || seen[question.Question] || len(question.Options) > maxAskOptions {
				return nil
			}
			seen[question.Question] = true
			field := codexQuestion{Prompt: escapeAskControls(question.Question), Other: true, Multi: question.Multi, key: question.Question, labels: map[string]string{}}
			for index, option := range question.Options {
				if strings.TrimSpace(option.Label) == "" {
					return nil
				}
				id := strconv.Itoa(index + 1)
				label := escapeAskControls(option.Label)
				if option.Description != "" {
					label += " — " + escapeAskControls(option.Description)
				}
				field.Options = append(field.Options, AskOption{ID: id, Label: label})
				field.labels[id] = option.Label
			}
			card.Questions = append(card.Questions, field)
		}
	default:
		detail, err := json.Marshal(request.Input)
		if err != nil {
			return nil
		}
		card.Detail = escapeAskControls(string(detail))
	}
	encoded, err := json.Marshal(card)
	if err != nil || len(encoded) > maxAskForm {
		return nil
	}
	return &claudeAsk{card: card, requestID: event.RequestID, input: request.Input}
}

func (ask *claudeAsk) decide(given claudeDecision) (claude.Reply, bool) {
	reply := claude.Reply{RequestID: ask.requestID}
	if given.Card != ask.card.ToolCallID {
		return reply, false
	}
	if ask.card.Kind != "question" {
		if given.Dismiss || len(given.Answers) != 0 {
			return reply, false
		}
		if given.Option == codexOptNo.ID {
			return reply, true
		}
		if given.Option != codexOptOnce.ID || ask.card.Shortened || ask.card.Oversize {
			return reply, false
		}
		reply.Input = ask.input
		return reply, true
	}
	if given.Option != "" {
		return reply, false
	}
	if given.Dismiss {
		return reply, len(given.Answers) == 0
	}
	if len(given.Answers) != len(ask.card.Questions) {
		return reply, false
	}
	answers := map[string]string{}
	remaining := maxAskAnswer
	for index, question := range ask.card.Questions {
		field := given.Answers[index]
		var parts []string
		seen := map[string]bool{}
		for _, id := range field.IDs {
			if seen[id] || question.labels[id] == "" {
				return reply, false
			}
			seen[id] = true
			parts = append(parts, question.labels[id])
		}
		if text := strings.TrimSpace(field.Text); text != "" {
			if strings.ContainsRune(text, 0) {
				return reply, false
			}
			parts = append(parts, text)
		}
		if len(parts) == 0 || !question.Multi && len(parts) != 1 {
			return reply, false
		}
		answer := strings.Join(parts, ", ")
		remaining -= len(answer)
		if remaining < 0 {
			return reply, false
		}
		answers[question.key] = answer
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(ask.input, &input) != nil {
		return reply, false
	}
	input["answers"], _ = json.Marshal(answers)
	reply.Input, _ = json.Marshal(input)
	return reply, true
}

func (server *Node) claudeRespond(_ context.Context, caller Caller, args json.RawMessage) (any, error) {
	var decision claudeDecision
	if json.Unmarshal(args, &decision) != nil || !claude.ValidID(decision.ID) || decision.Card == "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Claude Code decision")
	}
	host := server.claude
	host.mu.Lock()
	turn := host.running[decision.ID]
	if turn == nil || turn.ctx.Err() != nil || turn.asks[decision.Card] == nil {
		host.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeBadRequest, "Claude Code request expired")
	}
	reply, ok := turn.asks[decision.Card].decide(decision)
	if !ok {
		host.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeBadRequest, "answer does not match Claude Code request")
	}
	select {
	case turn.answers <- reply:
		delete(turn.asks, decision.Card)
		host.mu.Unlock()
	default:
		host.mu.Unlock()
		return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code busy")
	}
	server.claudeChanged(decision.ID, true, "answered")
	return map[string]bool{"answered": true}, nil
}
