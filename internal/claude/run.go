package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/procgroup"
)

type Turn struct {
	ID, Workspace, Text, Model, Effort, Mode string
	Resume                                   bool
}

type Request struct {
	Subtype string          `json:"subtype"`
	Tool    string          `json:"tool_name"`
	Input   json.RawMessage `json:"input"`
}

type Event struct {
	Type       string                                          `json:"type"`
	Subtype    string                                          `json:"subtype"`
	ID         string                                          `json:"session_id"`
	RequestID  string                                          `json:"request_id"`
	Request    Request                                         `json:"request"`
	Permission string                                          `json:"permissionMode"`
	APIError   bool                                            `json:"isApiErrorMessage"`
	Failed     bool                                            `json:"is_error"`
	Message    struct{ Content []struct{ Type, Name string } } `json:"message"`
}

type Reply struct {
	RequestID string
	Input     json.RawMessage
}

var ErrTurn = errors.New("Claude Code did not confirm the turn")

func (client Client) prepare(ctx context.Context, turn Turn) (*exec.Cmd, error) {
	if client.CLI == "" || !ValidID(turn.ID) || turn.Workspace == "" || turn.Text == "" {
		return nil, ErrUnavailable
	}
	switch turn.Mode {
	case "manual", "plan", "acceptEdits", "dontAsk":
	default:
		return nil, ErrUnavailable
	}
	exe := client.CLI
	var args []string
	if turn.Model != "" && turn.Model != "default" || turn.Effort != "" {
		if !supports(client.Models(ctx), turn.Model, turn.Effort) {
			return nil, ErrModel
		}
		if strings.Contains(turn.Model, "/") {
			exe = client.Magpie
			args = []string{"claude", "run"}
		}
		args = append(args, "--model", turn.Model)
		if turn.Effort != "" {
			args = append(args, "--effort", turn.Effort)
		}
	}
	args = append(args, "-p", "--verbose", "--safe-mode", "--input-format", "stream-json", "--output-format", "stream-json", "--permission-prompt-tool", "stdio", "--permission-mode", turn.Mode, "--strict-mcp-config", "--setting-sources", "user", "--disable-slash-commands")
	if turn.Resume {
		if !client.Idle(ctx, turn.ID) {
			return nil, ErrActive
		}
		args = append(args, "--resume", turn.ID)
	} else {
		args = append(args, "--session-id", turn.ID)
	}
	cmd := client.command(ctx, exe, args...)
	cmd.Dir = turn.Workspace
	return cmd, nil
}

func (client Client) Run(parent context.Context, turn Turn, notify func(Event), answers <-chan Reply) error {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	cmd, err := client.prepare(ctx, turn)
	if err != nil {
		return err
	}
	group := procgroup.New(cmd)
	cmd.Cancel = func() error { group.Kill(); return nil }
	input, err := cmd.StdinPipe()
	if err != nil {
		return ErrUnavailable
	}
	output, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return ErrUnavailable
	}
	defer group.Release()
	if group.Attach(cmd) != nil {
		group.Kill()
		_ = cmd.Wait()
		return ErrUnavailable
	}
	err = exchange(ctx, turn, input, output, notify, answers)
	_ = input.Close()
	if err != nil {
		cancel()
	}
	timer := time.AfterFunc(5*time.Second, cancel)
	waitErr := cmd.Wait()
	timer.Stop()
	if err != nil || waitErr != nil || ctx.Err() != nil {
		return ErrTurn
	}
	return nil
}

func exchange(ctx context.Context, turn Turn, input io.WriteCloser, output io.Reader, notify func(Event), answers <-chan Reply) error {
	encoder := json.NewEncoder(input)
	if encoder.Encode(map[string]any{"type": "user", "message": map[string]string{"role": "user", "content": turn.Text}}) != nil {
		return ErrTurn
	}
	stream := make(chan Event)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		defer close(stream)
		scan := bufio.NewScanner(output)
		scan.Buffer(nil, 8<<20)
		for scan.Scan() {
			var event Event
			if json.Unmarshal(scan.Bytes(), &event) != nil || event.Type == "" {
				return
			}
			select {
			case stream <- event:
			case <-stop:
				return
			}
		}
		if scan.Err() == nil {
			select {
			case stream <- Event{}:
			case <-stop:
			}
		}
	}()
	timer := time.NewTimer(25 * time.Second)
	defer timer.Stop()
	pending := map[string]bool{}
	seen := map[string]bool{}
	ready, success := false, false
	for {
		select {
		case <-ctx.Done():
			return ErrTurn
		case <-timer.C:
			return ErrTurn
		case reply := <-answers:
			if !pending[reply.RequestID] {
				continue
			}
			delete(pending, reply.RequestID)
			result := map[string]any{"behavior": "deny", "message": "Declined by user"}
			if reply.Input != nil {
				result = map[string]any{"behavior": "allow", "updatedInput": reply.Input}
			}
			wire := map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": reply.RequestID, "response": result}}
			if encoder.Encode(wire) != nil {
				return ErrTurn
			}
		case event, ok := <-stream:
			if !ok || event.ID != "" && event.ID != turn.ID {
				return ErrTurn
			}
			if event.Type == "" && success {
				return nil
			}
			if success {
				continue
			}
			switch event.Type {
			case "system":
				if event.Subtype != "init" {
					continue
				}
				if ready || event.ID != turn.ID || event.Permission != turn.Mode && !(turn.Mode == "manual" && event.Permission == "default") {
					return ErrTurn
				}
				ready = true
				timer.Stop()
			case "control_request":
				if !ready || event.RequestID == "" || seen[event.RequestID] || len(pending) >= 8 || event.Request.Subtype != "can_use_tool" {
					return ErrTurn
				}
				pending[event.RequestID] = true
				seen[event.RequestID] = true
			case "control_cancel_request":
				delete(pending, event.RequestID)
			case "result":
				if !ready || event.ID != turn.ID || event.Subtype != "success" || event.Failed || len(pending) != 0 {
					return ErrTurn
				}
				success = true
				_ = input.Close()
				timer.Reset(5 * time.Second)
				continue
			case "assistant", "user":
				if event.APIError {
					return ErrTurn
				}
				if !ready {
					continue
				}
			default:
				continue
			}
			notify(event)
		}
	}
}
