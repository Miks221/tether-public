package moltendb

import (
	"errors"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// The blocks an agent turn names are protobuf messages laid out as the
// layout says. Only these fields of them are read: a user message's text, id
// and time; an assistant message's text and time; a tool call's kind, time
// and the arguments its kind names for a summary. A result case the kind
// names as a failure marks the call refused; the result bytes stay unread.
// Reasoning, attached context, the prompt and other arguments are skipped.

var errBlock = errors.New("moltendb: undecodable block")

// field is one field of a protobuf message: v of a length-delimited one, x
// of a varint.
type field struct {
	num   protowire.Number
	bytes bool
	v     []byte
	x     uint64
}

// fields visits the fields of the message b. budget counts down every field
// of one block; groups, truncated values and running out of budget are
// errors. Values are sub-slices of b.
func fields(b []byte, budget *int, visit func(field)) error {
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			return errBlock
		}
		b = b[n:]
		if *budget--; *budget < 0 {
			return errBlock
		}
		f := field{num: num}
		switch typ {
		case protowire.BytesType:
			f.bytes = true
			f.v, n = protowire.ConsumeBytes(b)
		case protowire.VarintType:
			f.x, n = protowire.ConsumeVarint(b)
		case protowire.Fixed32Type, protowire.Fixed64Type:
			n = protowire.ConsumeFieldValue(num, typ, b)
		default:
			return errBlock
		}
		if n < 0 {
			return errBlock
		}
		b = b[n:]
		if typ == protowire.BytesType || typ == protowire.VarintType {
			visit(f)
		}
	}
	return nil
}

func is(f field, num int) bool { return num != 0 && int(f.num) == num }

// millis is a time in unix ms, 0 when it is not one.
func millis(x uint64) int64 {
	if x == 0 || x >= 1e15 {
		return 0
	}
	return int64(x)
}

// decodeUser reads a user message block: shown is false when it holds
// nothing a line shows.
func decodeUser(f TurnFields, b []byte) (id string, line db.Bubble, shown bool, err error) {
	budget := maxFields
	var text []byte
	var at uint64
	err = fields(b, &budget, func(fl field) {
		switch {
		case fl.bytes && is(fl, f.UserText):
			text = fl.v
		case fl.bytes && is(fl, f.UserID):
			if utf8.Valid(fl.v) {
				id = string(fl.v)
			}
		case !fl.bytes && is(fl, f.UserAt):
			at = fl.x
		}
	})
	if err != nil {
		return "", db.Bubble{}, false, err
	}
	if !utf8.Valid(text) {
		return "", db.Bubble{}, false, errBlock
	}
	line, shown = userLine(string(text), millis(at))
	return id, line, shown, nil
}

// decodeStep reads a step block into its lines: an assistant message's text,
// or the one line of a tool call of a kind the layout names. Any other step
// shows nothing.
func decodeStep(l *Layout, b []byte) ([]db.Bubble, error) {
	f := l.Turn
	budget := maxFields
	var kind int
	var body []byte
	err := fields(b, &budget, func(fl field) {
		if fl.bytes && (is(fl, f.Assistant) || is(fl, f.ToolCall)) {
			kind, body = int(fl.num), fl.v
		}
	})
	if err != nil {
		return nil, err
	}
	switch kind {
	case f.Assistant:
		var text []byte
		var at uint64
		err := fields(body, &budget, func(fl field) {
			switch {
			case fl.bytes && is(fl, f.AssistantText):
				text = fl.v
			case !fl.bytes && is(fl, f.AssistantAt):
				at = fl.x
			}
		})
		if err != nil || !utf8.Valid(text) {
			return nil, errBlock
		}
		s := strings.TrimSpace(string(text))
		if s == "" {
			return nil, nil
		}
		line := db.Bubble{Role: "assistant", CreatedAt: millis(at)}
		line.Text, line.Truncated = clip(s, db.MaxBubbleText)
		return []db.Bubble{line}, nil
	case f.ToolCall:
		return toolLine(l, body, &budget)
	}
	return nil, nil
}

// toolLine is the line of a tool call: its kind's name and the first of the
// kind's summary arguments that holds text, on one line.
func toolLine(l *Layout, call []byte, budget *int) ([]db.Bubble, error) {
	f := l.Turn
	var tool Tool
	var named bool
	var msg []byte
	var at uint64
	err := fields(call, budget, func(fl field) {
		if t, ok := l.Tools[int(fl.num)]; ok && fl.bytes {
			tool, named, msg = t, true, fl.v
		} else if !fl.bytes && is(fl, f.ToolCallAt) {
			at = fl.x
		}
	})
	if err != nil {
		return nil, err
	}
	if !named {
		return nil, nil
	}
	var args, result []byte
	refused := false
	if err := fields(msg, budget, func(fl field) {
		if !fl.bytes {
			return
		}
		if is(fl, f.ToolArgs) {
			args = fl.v
		} else if f.ToolResult != 0 && is(fl, f.ToolResult) {
			result = fl.v
		}
	}); err != nil {
		return nil, err
	}
	if len(tool.Fail) > 0 && len(result) > 0 {
		if err := fields(result, budget, func(fl field) {
			if !fl.bytes {
				return
			}
			for _, num := range tool.Fail {
				if is(fl, num) {
					refused = true
				}
			}
		}); err != nil {
			return nil, err
		}
	}
	// the first value of each summary field that holds text
	found := make([]string, len(tool.Summary))
	if err := fields(args, budget, func(fl field) {
		if !fl.bytes {
			return
		}
		for i, num := range tool.Summary {
			if is(fl, num) && found[i] == "" && utf8.Valid(fl.v) {
				found[i] = oneLine(string(fl.v))
			}
		}
	}); err != nil {
		return nil, err
	}
	summary := ""
	for _, s := range found {
		if s != "" {
			summary = s
			break
		}
	}
	line := &db.ToolCall{Name: tool.Name, Summary: summary}
	if refused {
		line.Status = "error"
	}
	return []db.Bubble{{Role: "tool", CreatedAt: millis(at), Tool: line}}, nil
}

// decodeCommand reads a shell turn's command block.
func decodeCommand(f TurnFields, b []byte) (string, error) {
	budget := maxFields
	var cmd []byte
	if err := fields(b, &budget, func(fl field) {
		if fl.bytes && is(fl, f.CommandText) {
			cmd = fl.v
		}
	}); err != nil {
		return "", err
	}
	if !utf8.Valid(cmd) {
		return "", errBlock
	}
	return string(cmd), nil
}
