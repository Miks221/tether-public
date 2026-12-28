package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

var (
	ErrQueueChanged     = errors.New("codex: queue changed")
	ErrQueueUnavailable = errors.New("codex: native queue unavailable")
)

func (paths Paths) FollowUpMode() (string, error) {
	file, err := os.Open(filepath.Join(paths.Home, "config.toml"))
	if errors.Is(err, os.ErrNotExist) {
		return "steer", nil
	}
	if err != nil {
		return "", err
	}
	defer file.Close()
	var config struct {
		Desktop struct {
			FollowUpQueueMode string
		}
	}
	if err := toml.NewDecoder(io.LimitReader(file, 4<<20)).Decode(&config); err != nil {
		return "", errors.New("codex: cannot read follow-up setting")
	}
	switch config.Desktop.FollowUpQueueMode {
	case "queue":
		return "queue", nil
	case "", "steer", "interrupt":
		return "steer", nil
	default:
		return "", errors.New("codex: unknown follow-up setting")
	}
}

type QueueRequest struct {
	Action   string
	ID       string
	Text     string
	Expected string
	Position int
	Options  TurnOptions
}

type QueueRow struct {
	ID       string
	Text     string
	Editable bool
}

type QueueResult struct {
	Rows         []QueueRow
	SubmissionID string
}

type queuedInput struct {
	ID    string
	Input []struct {
		Type     string
		Text     string
		Elements []json.RawMessage `json:"text_elements"`
	}
}

func (item queuedInput) row() QueueRow {
	var parts []string
	for _, part := range item.Input {
		switch part.Type {
		case "text":
			parts = append(parts, part.Text)
		case "image", "localImage":
			parts = append(parts, "[图片]")
		default:
			parts = append(parts, "[附件]")
		}
	}
	plain := len(item.Input) == 1 && item.Input[0].Type == "text" && len(item.Input[0].Elements) == 0
	return QueueRow{ID: item.ID, Text: strings.Join(parts, " "), Editable: plain}
}

func (client *FirstTurn) queueRows(ctx context.Context, thread string) ([]QueueRow, error) {
	params := map[string]any{"threadId": thread, "limit": 50}
	var rows []QueueRow
	seen := map[string]bool{}
	for page := 0; page < 10; page++ {
		raw, err := client.call(ctx, "thread/queue/list", params)
		if err != nil {
			var rpc *serverError
			if errors.As(err, &rpc) && rpc.code == -32601 {
				return nil, ErrQueueUnavailable
			}
			return nil, err
		}
		var reply struct {
			Data       []queuedInput
			NextCursor *string
		}
		if json.Unmarshal(raw, &reply) != nil || reply.Data == nil || len(reply.Data) > 50 {
			return nil, ErrQueueChanged
		}
		for _, item := range reply.Data {
			if !ValidID(item.ID) || seen[item.ID] || len(item.Input) == 0 {
				return nil, ErrQueueChanged
			}
			seen[item.ID] = true
			rows = append(rows, item.row())
		}
		if reply.NextCursor == nil {
			return rows, nil
		}
		if *reply.NextCursor == "" || params["cursor"] == *reply.NextCursor {
			return nil, ErrQueueChanged
		}
		params["cursor"] = *reply.NextCursor
	}
	return nil, ErrQueueChanged
}

func SharedQueue(ctx context.Context, paths Paths, thread Thread, request QueueRequest) (QueueResult, error) {
	var result QueueResult
	if !ValidID(thread.ID) {
		return result, ErrBadID
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	client, _, err := startShared(ctx, paths, time.Minute)
	if err != nil {
		return result, err
	}
	defer func() { client.Kill(); <-client.Done() }()
	if err := client.initialize(ctx, true); err != nil {
		return result, err
	}
	if request.Action == "" {
		result.Rows, err = client.queueRows(ctx, thread.ID)
		return result, err
	}
	if request.Action != "cancel" {
		raw, err := client.call(ctx, "thread/read", map[string]any{"threadId": thread.ID, "includeTurns": false})
		if err != nil {
			return result, err
		}
		var current threadReply
		if json.Unmarshal(raw, &current) != nil || current.Thread.ID != thread.ID || !sameFile(current.Thread.Path, thread.Rollout) {
			return result, ErrQueueChanged
		}
		if status := current.Thread.Status.Type; status != "active" && status != "idle" {
			return result, ErrQueueUnavailable
		}
		policy, err := executionFor(request.Options.Execution)
		if err != nil {
			return result, err
		}
		if err := client.checkShared(ctx, thread, request.Options, policy); err != nil {
			return result, err
		}
	}
	rows, err := client.queueRows(ctx, thread.ID)
	if err != nil {
		return result, err
	}
	if request.Action == "add" {
		if strings.TrimSpace(request.Text) == "" {
			return result, ErrSteerOptions
		}
		result.SubmissionID, err = client.enqueue(ctx, thread.ID, request.Text, request.Options.Images)
		return result, err
	}
	return result, client.changeQueue(ctx, thread.ID, rows, request)
}

func (client *FirstTurn) changeQueue(ctx context.Context, thread string, rows []QueueRow, request QueueRequest) error {
	index := slices.IndexFunc(rows, func(row QueueRow) bool { return row.ID == request.ID })
	if index < 0 {
		return ErrQueueChanged
	}
	params := map[string]any{"threadId": thread, "queuedSubmissionId": request.ID}
	var method string
	switch request.Action {
	case "edit":
		if !rows[index].Editable || rows[index].Text != request.Expected || strings.TrimSpace(request.Text) == "" {
			return ErrQueueChanged
		}
		method = "update"
		params["input"] = TurnInput(request.Text, nil)
	case "move":
		if request.Position < 1 || request.Position > len(rows) {
			return ErrQueueChanged
		}
		ids := make([]string, len(rows))
		for pos, row := range rows {
			ids[pos] = row.ID
		}
		ids = slices.Delete(ids, index, index+1)
		params = map[string]any{"threadId": thread, "queuedSubmissionIds": slices.Insert(ids, request.Position-1, request.ID)}
		method = "reorder"
	case "cancel":
		method = "delete"
	default:
		return ErrQueueChanged
	}
	raw, err := client.call(ctx, "thread/queue/"+method, params)
	if err != nil {
		return dispatchError(err)
	}
	var reply struct {
		Deleted          *bool
		QueuedSubmission queuedInput
	}
	if json.Unmarshal(raw, &reply) != nil || string(raw) == "null" {
		return ErrUnconfirmed
	}
	if method == "delete" {
		if reply.Deleted == nil {
			return ErrUnconfirmed
		}
		if !*reply.Deleted {
			return ErrQueueChanged
		}
	}
	if method == "update" && (reply.QueuedSubmission.ID != request.ID || reply.QueuedSubmission.row().Text != request.Text) {
		return ErrUnconfirmed
	}
	return nil
}
