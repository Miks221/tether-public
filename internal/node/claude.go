package node

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/claude"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/webpush"
)

const hostClaude = "claude"

type claudeHost struct {
	client  claude.Client
	mu      sync.Mutex
	running map[string]*claudeTurn
	closed  bool
	workers sync.WaitGroup
}

type claudeTurn struct {
	ctx     context.Context
	cancel  context.CancelFunc
	id      string
	ack     chan error
	asks    map[string]*claudeAsk
	answers chan claude.Reply
	row     db.Conversation
	model   string
	effort  string
}

func (host *claudeHost) close() {
	if host == nil {
		return
	}
	host.mu.Lock()
	host.closed = true
	for _, turn := range host.running {
		turn.cancel()
	}
	host.mu.Unlock()
	host.workers.Wait()
}

func (server *Node) registerClaude() {
	cfg := server.cfg.Claude
	host := &claudeHost{running: make(map[string]*claudeTurn)}
	if !cfg.Disabled {
		host.client = claude.New(cfg.Home, cfg.Executable, cfg.Magpie)
	}
	server.claude = host
	server.Handle(string(capability.ClaudeStatus), server.claudeStatus)
	register := func(action capability.Action, handler Handler) {
		server.Handle(string(action), func(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
			if caller.Share != "" || caller.Remote && (action == capability.ClaudeInteractionRespond || action == capability.ClaudeConversationSend || action == capability.ClaudeInterrupt) && !server.deviceHas(caller.Device, capability.ClaudeConversationRead) {
				return nil, &protocol.Error{Code: protocol.CodeUnauthorized}
			}
			if cfg.Disabled {
				return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code disabled")
			}
			return handler(ctx, caller, args)
		})
	}
	register(capability.ClaudeConversationsList, server.claudeList)
	register(capability.ClaudeConversationRead, server.claudeRead)
	register(capability.ClaudeConversationNew, server.claudeStart(false))
	register(capability.ClaudeConversationSend, server.claudeStart(true))
	register(capability.ClaudeInterrupt, server.claudeInterrupt)
	register(capability.ClaudeInteractionRespond, server.claudeRespond)
	register(capability.ClaudeModels, server.claudeModels)
}

func (server *Node) claudeStatus(_ context.Context, _ Caller, _ json.RawMessage) (any, error) {
	host := server.claude
	host.mu.Lock()
	defer host.mu.Unlock()
	questions := 0
	for _, turn := range host.running {
		questions += len(turn.asks)
	}
	return map[string]any{"enabled": !server.cfg.Claude.Disabled, "cli": host.client.CLI != "", "magpie": host.client.Magpie != "", "generating": len(host.running), "questions": questions}, nil
}

func (server *Node) claudeList(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var query struct {
		Limit     int
		Workspace string
	}
	if err := decodeArgs(args, &query); err != nil {
		return nil, err
	}
	host := server.claude
	rows, err := host.client.List(ctx, query.Limit, query.Workspace)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code history unavailable")
	}
	host.mu.Lock()
	for id, turn := range host.running {
		if query.Workspace != "" && turn.row.Workspace != query.Workspace {
			continue
		}
		index := slices.IndexFunc(rows, func(row db.Conversation) bool { return row.ID == id })
		if index < 0 {
			rows = append(rows, turn.row)
			index = len(rows) - 1
		}
		rows[index].Generating = true
		rows[index].Asking = len(turn.asks) > 0
		rows[index].Status = "generating"
		rows[index].UpdatedAt = max(rows[index].UpdatedAt, turn.row.UpdatedAt)
	}
	host.mu.Unlock()
	slices.SortStableFunc(rows, func(left, right db.Conversation) int { return cmp.Compare(right.UpdatedAt, left.UpdatedAt) })
	if query.Limit <= 0 {
		query.Limit = db.DefaultLimit
	}
	rows = rows[:min(len(rows), query.Limit, db.MaxLimit)]
	for index, row := range rows {
		rows[index].Activity = server.rowActivity(hostClaude, row.ID, row.Generating && !row.Asking)
	}
	return rows, nil
}

type claudePage struct {
	db.Page
	Generating    bool               `json:"generating"`
	Asks          []codexAskCard     `json:"asks"`
	Activity      *protocol.Activity `json:"activity"`
	RunningTurnID string             `json:"running_turn_id,omitempty"`
}

func (server *Node) claudeRead(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var query struct {
		ID     string
		Limit  int
		After  int64 `json:"after_rowid"`
		Before int64 `json:"before_rowid"`
	}
	if json.Unmarshal(args, &query) != nil || !claude.ValidID(query.ID) || query.After < 0 || query.Before < 0 || query.After > 0 && query.Before > 0 {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Claude Code conversation")
	}
	host := server.claude
	record, err := host.client.Read(ctx, query.ID, db.ReadOptions{Limit: query.Limit, AfterRowID: query.After, BeforeRowID: query.Before})
	page := claudePage{Page: record.Page, Asks: []codexAskCard{}, Activity: server.activityOf(hostClaude, query.ID)}
	host.mu.Lock()
	defer host.mu.Unlock()
	turn := host.running[query.ID]
	if turn != nil {
		page.Generating = true
		page.RunningTurnID = turn.id
		for _, ask := range turn.asks {
			page.Asks = append(page.Asks, ask.card)
		}
		if err != nil {
			page.Bubbles = []db.Bubble{}
			page.NextAfterRowID = query.After
		}
	} else if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such Claude Code conversation")
	}
	return page, nil
}

func (server *Node) claudeModels(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var query struct{ ID string }
	if json.Unmarshal(args, &query) != nil || query.ID != "" && !claude.ValidID(query.ID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Claude Code conversation")
	}
	host := server.claude
	if host.client.CLI == "" {
		return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code CLI not installed")
	}
	models := host.client.Models(ctx)
	current, effort := "default", ""
	if query.ID != "" && (!caller.Remote || server.deviceHas(caller.Device, capability.ClaudeConversationRead)) {
		if record, err := host.client.Read(ctx, query.ID, db.ReadOptions{Limit: 1}); err == nil && record.Model != "" {
			current = record.Model
		}
		host.mu.Lock()
		if turn := host.running[query.ID]; turn != nil && turn.model != "" {
			current, effort = turn.model, turn.effort
		}
		host.mu.Unlock()
	}
	return map[string]any{"models": models, "current": map[string]string{"model_id": current, "effort": effort}}, nil
}

func (server *Node) claudeStart(resume bool) Handler {
	return func(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
		var request struct {
			ID, Workspace, Text, Prompt, Model, Effort string
			Attachments                                []string
		}
		if err := decodeArgs(args, &request); err != nil {
			return nil, err
		}
		if len(request.Attachments) > 0 {
			return nil, attachRefused("Claude Code")
		}
		if !resume && request.Prompt != "" {
			request.Text = request.Prompt
		}
		if !promptText(request.Text) || resume && !claude.ValidID(request.ID) || !resume && request.ID != "" {
			return nil, protocol.NewError(protocol.CodeBadRequest, "invalid Claude Code request")
		}
		host := server.claude
		if host.client.CLI == "" {
			return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code CLI not installed")
		}
		if resume {
			record, err := host.client.Read(ctx, request.ID, db.ReadOptions{Limit: 1})
			if err != nil {
				return nil, protocol.NewError(protocol.CodeBadRequest, "no such Claude Code conversation")
			}
			request.Workspace = record.Workspace
			if request.Model == "" && strings.Contains(record.Model, "/") {
				request.Model = record.Model
			}
		} else {
			request.ID = uuid4()
		}
		workspace, err := server.projectFolder(request.Workspace, "Claude Code", host.client.Home)
		if err != nil {
			return nil, err
		}
		spec := claude.Turn{ID: request.ID, Workspace: workspace, Text: request.Text, Model: request.Model, Effort: request.Effort, Mode: server.executionMode(hostClaude), Resume: resume}
		host.mu.Lock()
		if host.closed || host.running[spec.ID] != nil || len(host.running) >= 3 {
			host.mu.Unlock()
			return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code busy")
		}
		life, cancel := context.WithTimeout(server.ctx, 6*time.Hour)
		turn := &claudeTurn{ctx: life, cancel: cancel, id: uuid4(), model: spec.Model, effort: spec.Effort,
			row: db.Conversation{ID: spec.ID, Workspace: workspace, Title: clipTitle(strings.SplitN(strings.TrimSpace(spec.Text), "\n", 2)[0]), UpdatedAt: server.now().UnixMilli()},
			ack: make(chan error, 1), answers: make(chan claude.Reply, 8), asks: map[string]*claudeAsk{}}
		host.running[spec.ID] = turn
		host.workers.Add(1)
		server.cp.invalidate(hostClaude, spec.ID)
		host.mu.Unlock()
		server.beginBusy()
		go server.runClaude(turn, spec)
		select {
		case err := <-turn.ack:
			if err != nil {
				return nil, protocol.NewError(protocol.CodeUnavailable, "%s", err.Error())
			}
			return map[string]any{"conversation": spec.ID, "sent": true}, nil
		case <-ctx.Done():
			cancel()
			return nil, protocol.NewError(protocol.CodeUnavailable, "Claude Code launch unconfirmed")
		}
	}
}

func (server *Node) claudeChanged(id string, running bool, action string) {
	server.EmitData(protocol.EventConversation, id, map[string]any{"type": hostClaude, "generating": running, "action": action})
	server.EmitData(protocol.EventConversationsChanged, "", map[string]any{"ids": []string{id}, "host": hostClaude})
	server.noteHost(hostClaude, id)
}

func (server *Node) runClaude(turn *claudeTurn, spec claude.Turn) {
	host := server.claude
	defer host.workers.Done()
	defer server.endBusy()
	defer turn.cancel()
	started := false
	err := host.client.Run(turn.ctx, spec, func(event claude.Event) {
		switch event.Type {
		case "system":
			started = true
			turn.ack <- nil
			server.claudeChanged(spec.ID, true, "sent")
		case "control_request":
			ask := claudeCard(event)
			if ask == nil {
				select {
				case turn.answers <- claude.Reply{RequestID: event.RequestID}:
				default:
					turn.cancel()
				}
				return
			}
			host.mu.Lock()
			turn.asks[ask.card.ToolCallID] = ask
			host.mu.Unlock()
			server.claudeChanged(spec.ID, true, "ask")
			server.convPush(webpush.KindAsk, hostClaude, spec.ID, ask.card.ToolCallID)
		case "control_cancel_request":
			host.mu.Lock()
			for key, ask := range turn.asks {
				if ask.requestID == event.RequestID {
					delete(turn.asks, key)
				}
			}
			host.mu.Unlock()
			server.claudeChanged(spec.ID, true, "answered")
		case "assistant", "user":
			activity := protocol.Activity{Kind: protocol.ActivityWorking}
			for _, block := range event.Message.Content {
				switch block.Type {
				case "tool_use":
					if askID(block.Name) {
						activity = protocol.Activity{Kind: protocol.ActivityTool, Name: block.Name}
					}
				case "thinking":
					activity = protocol.Activity{Kind: protocol.ActivityThinking}
				case "text":
					activity = protocol.Activity{Kind: protocol.ActivityReplying}
				}
			}
			server.setActivity(hostClaude, spec.ID, &activity)
			server.EmitData(protocol.EventConversation, spec.ID, map[string]any{"type": hostClaude, "generating": true})
		}
	}, turn.answers)
	host.mu.Lock()
	delete(host.running, spec.ID)
	if !started {
		host.mu.Unlock()
		if err == nil {
			err = claude.ErrTurn
		}
		turn.ack <- err
		server.noteHost(hostClaude)
		return
	}
	action := "turn_ended"
	switch {
	case errors.Is(turn.ctx.Err(), context.Canceled):
		action = "turn_interrupted"
		server.cp.invalidate(hostClaude, spec.ID)
	case err != nil:
		action = "turn_failed"
		server.convPush(webpush.KindError, hostClaude, spec.ID, turn.id)
	default:
		server.convPush(webpush.KindDone, hostClaude, spec.ID, turn.id)
	}
	host.mu.Unlock()
	server.claudeChanged(spec.ID, false, action)
}

func (server *Node) claudeInterrupt(_ context.Context, _ Caller, args json.RawMessage) (any, error) {
	var request struct {
		ID   string
		Turn string `json:"turn_id"`
	}
	if json.Unmarshal(args, &request) != nil || !claude.ValidID(request.ID) || !claude.ValidID(request.Turn) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "Claude Code turn required")
	}
	host := server.claude
	host.mu.Lock()
	defer host.mu.Unlock()
	turn := host.running[request.ID]
	if turn == nil || turn.id != request.Turn {
		return nil, protocol.NewError(protocol.CodeBadRequest, "Claude Code turn expired")
	}
	turn.cancel()
	return map[string]bool{"interrupted": true}, nil
}
