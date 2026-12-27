package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"time"
)

var (
	ErrModelRefused = errors.New("codex: model or effort refused")
	ErrActiveWriter = errors.New("codex: another client owns this thread")
	ErrUnconfirmed  = errors.New("codex: no confirmation after dispatch")
	ErrSteerOptions = errors.New("codex: live input cannot change turn settings or execution policy")
)

type serverError struct {
	code    int
	message string
}

func (e *serverError) Error() string { return "codex: app-server: " + e.message }

func dispatchError(err error) error {
	var rpc *serverError
	if errors.As(err, &rpc) {
		return err
	}
	return ErrUnconfirmed
}

// Never drop a queue item for a temporary outage or an unrelated RPC error.
func choiceError(err error, opt TurnOptions) error {
	var rpc *serverError
	if (opt.Model == "" && opt.Effort == "") || !errors.As(err, &rpc) {
		return err
	}
	reason := strings.ToLower(rpc.message)
	if rpc.code == -32602 && (strings.Contains(reason, "model") || strings.Contains(reason, "effort")) {
		return ErrModelRefused
	}
	for _, field := range []string{"model", "effort", "reasoning effort", "reasoning_effort"} {
		for _, kind := range []string{"unknown ", "invalid ", "unsupported ", "unrecognized "} {
			if strings.Contains(reason, kind+field) {
				return ErrModelRefused
			}
		}
	}
	return err
}

type threadReply struct {
	Thread struct {
		ID     string `json:"id"`
		Path   string `json:"path"`
		Status struct {
			Type  string   `json:"type"`
			Flags []string `json:"activeFlags"`
		} `json:"status"`
	} `json:"thread"`
	Cwd      string   `json:"cwd"`
	Roots    []string `json:"runtimeWorkspaceRoots"`
	Approval string   `json:"approvalPolicy"`
	Reviewer string   `json:"approvalsReviewer"`
	Model    string   `json:"model"`
	Effort   string   `json:"reasoningEffort"`
	Sandbox  struct {
		Type     string   `json:"type"`
		Network  *bool    `json:"networkAccess"`
		Writable []string `json:"writableRoots"`
	} `json:"sandbox"`
}

func (settings ModelSettings) permits(options TurnOptions) bool {
	return (options.Model == "" || options.Model == settings.Model) &&
		(options.Effort == "" || options.Effort == settings.Effort)
}

func sameFile(a, b string) bool {
	if PlainPath(a) != PlainPath(b) {
		return false
	}
	x, err := os.Stat(a)
	y, other := os.Stat(b)
	return err == nil && other == nil && os.SameFile(x, y)
}

func (r threadReply) matches(t Thread, cwd string) bool {
	return r.Thread.ID == t.ID && r.Thread.Status.Type == "idle" &&
		sameFile(r.Thread.Path, t.Rollout) && sameFile(r.Cwd, cwd) &&
		len(r.Roots) == 1 && sameFile(r.Roots[0], cwd)
}

// Delivery distinguishes a running turn from a submission accepted into
// another client's native queue. Neither can be dispatched a second time.
type Delivery struct {
	TurnID       string
	SubmissionID string
}

// ResumeTurn uses only the indexed thread ID. ctx bounds the handshakes;
// once acknowledged, the managed turn lives with the node, not the caller.
// Empty text is reserved for Resume, never for a queued user message.
func ResumeTurn(ctx, life context.Context, p Paths, t Thread, cwd, text string, opt TurnOptions) (*FirstTurn, Delivery, error) {
	if !ValidID(t.ID) {
		return nil, Delivery{}, ErrBadID
	}
	f, run, err := startAppServer(life, p, cwd, FirstTurnLimit)
	if err != nil {
		return nil, Delivery{}, err
	}
	start, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	stop := context.AfterFunc(run, cancel)
	defer stop()
	err = f.begin(start, cwd, text, opt, nil, t)
	if err == nil {
		return f, Delivery{TurnID: f.turn}, nil
	}
	var receipt Delivery
	// The writer remains in charge. Its queue accepts plain input, NOT a
	// model/effort override or a Resume. Never silently discard those.
	if errors.Is(err, ErrActiveWriter) && !opt.NoQueue && text != "" && opt.Model == "" && opt.Effort == "" && len(opt.Images) == 0 {
		receipt.SubmissionID, err = f.enqueue(start, t.ID, text)
	}
	f.Kill()
	<-f.done
	return nil, receipt, err
}

func (f *FirstTurn) enqueue(ctx context.Context, thread, text string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	msg := newID()
	raw, err := f.call(ctx, "thread/queue/add", map[string]any{
		"threadId": thread, "clientUserMessageId": msg, "input": TurnInput(text, nil),
	})
	if err != nil {
		return "", dispatchError(err)
	}
	var r struct {
		Item struct {
			ID       string `json:"id"`
			ClientID string `json:"clientUserMessageId"`
		} `json:"queuedSubmission"`
	}
	if json.Unmarshal(raw, &r) != nil || r.Item.ClientID != msg || !ValidID(r.Item.ID) {
		return "", ErrUnconfirmed
	}
	return r.Item.ID, nil
}
