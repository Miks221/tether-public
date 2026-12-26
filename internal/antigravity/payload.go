package antigravity

import (
	"bytes"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// step_payload is the gemini_coder.Step message. step_format 0 is protobuf.
// Field numbers are the ones in the app's trajectory.proto descriptor.
const (
	stepFormatProto = 0

	maxOfflineSteps = 20000
	maxStepBlob     = 512 << 10
	maxProtoFields  = 100000
	maxProtoItems   = 64

	pfMetadata   = 5
	pfCodeAction = 10
	pfGrep       = 13
	pfViewFile   = 14
	pfListDir    = 15
	pfUser       = 19
	pfPlanner    = 20
	pfError      = 24
	pfRun        = 28
	pfFind       = 34
	pfReadURL    = 40
	pfSearchWeb  = 42
	pfMcp        = 47
	pfNotify     = 94
	pfFileChange = 98
	pfGeneric    = 140
	pfAsk        = 154
)

var errPayload = errors.New("antigravity step payload")

func decodeStep(stepType, status, format int, meta, payload []byte) Step {
	st := Step{Type: Flex(strconv.Itoa(stepType)), Status: Flex(strconv.Itoa(status))}
	if len(meta) > 0 && len(meta) <= maxStepBlob {
		st.Metadata = decodeMetadata(meta)
	}
	if format != stepFormatProto || len(payload) == 0 || len(payload) > maxStepBlob {
		return st
	}
	body, err := payloadStep(payload)
	if err != nil {
		return st
	}
	body.Type = st.Type
	body.Status = st.Status
	if st.Metadata != nil {
		body.Metadata = st.Metadata
	}
	return body
}

func stepPayloadOK(b []byte) bool {
	if len(b) == 0 {
		return true
	}
	if len(b) > maxStepBlob {
		return false
	}
	return forFields(b, func(int, protowire.Type, uint64, []byte) error { return nil }) == nil
}

func payloadStep(b []byte) (Step, error) {
	var st Step
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		var err error
		switch num {
		case pfMetadata:
			if st.Metadata == nil {
				st.Metadata = decodeMetadata(raw)
			}
		case pfUser:
			st.UserInput, err = decodeUser(raw)
		case pfPlanner:
			st.PlannerResponse, err = decodePlanner(raw)
		case pfError:
			st.ErrorMessage, err = decodeErrorMessage(raw)
		case pfRun:
			st.RunCommand, err = decodeRun(raw)
		case pfViewFile:
			st.ViewFile, err = decodePath(raw, func(s string) *ViewFile { return &ViewFile{AbsolutePathURI: s} })
		case pfGrep:
			st.GrepSearch, err = decodeStringField(raw, 1, func(s string) *GrepSearch { return &GrepSearch{Query: s} })
		case pfCodeAction:
			st.CodeAction, err = decodeStringField(raw, 26, func(s string) *CodeAction { return &CodeAction{Description: s} })
		case pfFileChange:
			st.FileChange, err = decodePath(raw, func(s string) *FileChange { return &FileChange{AbsolutePathURI: s} })
		case pfSearchWeb:
			st.SearchWeb, err = decodeStringField(raw, 1, func(s string) *SearchWeb { return &SearchWeb{Query: s} })
		case pfReadURL:
			st.ReadURLContent, err = decodeStringField(raw, 1, func(s string) *ReadURL { return &ReadURL{URL: s} })
		case pfListDir:
			st.ListDirectory, err = decodePath(raw, func(s string) *ListDirectory { return &ListDirectory{DirectoryPathURI: s} })
		case pfFind:
			st.Find, err = decodeStringField(raw, 1, func(s string) *Find { return &Find{Pattern: s} })
		case pfMcp:
			st.McpTool, err = decodeMcp(raw)
		case pfNotify:
			st.NotifyUser, err = decodeNotify(raw)
		case pfAsk:
			st.AskQuestion, err = decodeAsk(raw)
		case pfGeneric:
			st.Generic, err = decodeGeneric(raw)
		}
		return err
	})
	return st, err
}

func forFields(b []byte, fn func(num int, wt protowire.Type, v uint64, raw []byte) error) error {
	n := 0
	for len(b) > 0 {
		n++
		if n > maxProtoFields {
			return errPayload
		}
		num, wt, k := protowire.ConsumeTag(b)
		if k < 0 {
			return errPayload
		}
		b = b[k:]
		var v uint64
		var raw []byte
		switch wt {
		case protowire.VarintType:
			v, k = protowire.ConsumeVarint(b)
		case protowire.BytesType:
			raw, k = protowire.ConsumeBytes(b)
		case protowire.Fixed32Type:
			_, k = protowire.ConsumeFixed32(b)
		case protowire.Fixed64Type:
			_, k = protowire.ConsumeFixed64(b)
		default:
			return errPayload
		}
		if k < 0 {
			return errPayload
		}
		b = b[k:]
		if err := fn(int(num), wt, v, raw); err != nil {
			return err
		}
	}
	return nil
}

func textOf(raw []byte) (string, bool) {
	if len(raw) == 0 || bytes.IndexByte(raw, 0) >= 0 || !utf8.Valid(raw) {
		return "", false
	}
	return clip(string(raw), db.MaxBubbleText), true
}

func decodeMetadata(b []byte) *StepMetadata {
	if len(b) == 0 || len(b) > maxStepBlob {
		return nil
	}
	md := &StepMetadata{}
	any := false
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		switch num {
		case 1:
			if wt != protowire.BytesType {
				return nil
			}
			if t, ok := decodeTime(raw); ok {
				md.CreatedAt = FlexTime{Time: t}
				any = true
			}
		case 30, 31:
			if wt != protowire.BytesType {
				return nil
			}
			s, ok := textOf(raw)
			if !ok {
				return nil
			}
			if num == 30 {
				md.ToolSummary = s
			} else {
				md.ToolAction = s
			}
			any = true
		}
		return nil
	})
	if err != nil || !any {
		return nil
	}
	return md
}

func decodeTime(b []byte) (time.Time, bool) {
	var sec int64
	var nanos int32
	ok := false
	err := forFields(b, func(num int, wt protowire.Type, v uint64, _ []byte) error {
		if wt != protowire.VarintType {
			return nil
		}
		switch num {
		case 1:
			sec = int64(v)
			ok = true
		case 2:
			nanos = int32(v)
		}
		return nil
	})
	if err != nil || !ok {
		return time.Time{}, false
	}
	return time.Unix(sec, int64(nanos)).UTC(), true
}

func decodeUser(b []byte) (*UserInput, error) {
	u := &UserInput{}
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		switch num {
		case 1:
			if s, ok := textOf(raw); ok {
				u.Query = s
			}
		case 2:
			if s, ok := textOf(raw); ok {
				u.UserResponse = s
			}
		case 3:
			if len(u.Items) >= maxProtoItems {
				return nil
			}
			s, err := itemText(raw)
			if err != nil {
				return err
			}
			if s != "" {
				u.Items = append(u.Items, TextOrScope{Text: s})
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

func itemText(b []byte) (string, error) {
	var s string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num == 1 && wt == protowire.BytesType {
			if t, ok := textOf(raw); ok {
				s = t
			}
		}
		return nil
	})
	return s, err
}

func decodePlanner(b []byte) (*Planner, error) {
	p := &Planner{}
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		s, ok := textOf(raw)
		if !ok {
			return nil
		}
		switch num {
		case 1:
			p.Response = s
		case 8:
			p.ModifiedResponse = s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return p, nil
}

func decodeErrorMessage(b []byte) (*ErrorMessage, error) {
	var details *ErrorDetails
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num != 3 || wt != protowire.BytesType {
			return nil
		}
		d, err := decodeErrorDetails(raw)
		details = d
		return err
	})
	if err != nil {
		return nil, err
	}
	if details == nil {
		return &ErrorMessage{}, nil
	}
	return &ErrorMessage{Error: details}, nil
}

func decodeErrorDetails(b []byte) (*ErrorDetails, error) {
	d := &ErrorDetails{}
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		s, ok := textOf(raw)
		if !ok {
			return nil
		}
		switch num {
		case 1:
			d.UserErrorMessage = s
		case 2:
			d.ShortError = s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return d, nil
}

func decodeRun(b []byte) (*RunCommand, error) {
	r := &RunCommand{}
	var command string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		s, ok := textOf(raw)
		if !ok {
			return nil
		}
		switch num {
		case 1:
			command = s
		case 23:
			r.CommandLine = s
		case 25:
			r.ProposedCommandLine = s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if r.CommandLine == "" {
		r.CommandLine = command
	}
	return r, nil
}

func decodePath[T any](b []byte, make func(string) *T) (*T, error) {
	return decodeStringField(b, 1, make)
}

func decodeStringField[T any](b []byte, field int, make func(string) *T) (*T, error) {
	var s string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num == field && wt == protowire.BytesType {
			if t, ok := textOf(raw); ok {
				s = t
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return make(s), nil
}

func decodeMcp(b []byte) (*MCPTool, error) {
	m := &MCPTool{}
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		switch num {
		case 1:
			if s, ok := textOf(raw); ok {
				m.ServerName = s
			}
		case 2:
			name, err := toolName(raw)
			if err != nil {
				return err
			}
			if name != "" {
				m.ToolCall = &struct {
					Name string `json:"name"`
				}{Name: name}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m, nil
}

func toolName(b []byte) (string, error) {
	var name string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num == 2 && wt == protowire.BytesType {
			if s, ok := textOf(raw); ok {
				name = s
			}
		}
		return nil
	})
	return name, err
}

func decodeNotify(b []byte) (*NotifyUser, error) {
	n := &NotifyUser{}
	err := forFields(b, func(num int, wt protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 2:
			if wt == protowire.BytesType {
				if s, ok := textOf(raw); ok {
					n.NotificationContent = s
				}
			}
		case 3:
			if wt == protowire.VarintType {
				n.IsBlocking = v != 0
			}
		case 7:
			if wt == protowire.VarintType {
				n.AskForUserFeedback = v != 0
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return n, nil
}

func decodeAsk(b []byte) (*AskQuestion, error) {
	q := &AskQuestion{}
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num != 1 || wt != protowire.BytesType || len(q.Questions) >= maxProtoItems {
			return nil
		}
		one, err := decodeQuestion(raw)
		if err != nil {
			return err
		}
		q.Questions = append(q.Questions, one)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return q, nil
}

func decodeQuestion(b []byte) (Question, error) {
	var q Question
	err := forFields(b, func(num int, wt protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			if wt == protowire.BytesType {
				if s, ok := textOf(raw); ok {
					q.Question = s
				}
			}
		case 2:
			if wt != protowire.BytesType || len(q.Options) >= maxProtoItems {
				return nil
			}
			opt, err := decodeOption(raw)
			if err != nil {
				return err
			}
			q.Options = append(q.Options, opt)
		case 3:
			if wt == protowire.VarintType {
				q.IsMultiSelect = v != 0
			}
		}
		return nil
	})
	return q, err
}

func decodeOption(b []byte) (QuestionOpt, error) {
	var o QuestionOpt
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		s, ok := textOf(raw)
		if !ok {
			return nil
		}
		switch num {
		case 1:
			o.ID = s
		case 2:
			o.Text = s
		}
		return nil
	})
	return o, err
}

func decodeGeneric(b []byte) (*Generic, error) {
	g := &Generic{}
	var title string
	var hidden bool
	saw := false
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if wt != protowire.BytesType {
			return nil
		}
		switch num {
		case 1:
			key, err := argKey(raw)
			if err != nil {
				return err
			}
			if key == "steps" {
				if g.Args == nil {
					g.Args = map[string]json.RawMessage{}
				}
				g.Args["steps"] = json.RawMessage("null")
			}
		case 2:
			t, h, ok, err := decodeGenericResult(raw)
			if err != nil {
				return err
			}
			if ok {
				title, hidden, saw = t, h, true
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if saw {
		setGenericRender(g, hidden, title)
	}
	return g, nil
}

func argKey(b []byte) (string, error) {
	var key string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num == 1 && wt == protowire.BytesType {
			if s, ok := textOf(raw); ok {
				key = s
			}
		}
		return nil
	})
	return key, err
}

func decodeGenericResult(b []byte) (title string, hidden, saw bool, err error) {
	err = forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num != 3 || wt != protowire.BytesType {
			return nil
		}
		t, h, e := decodeRender(raw)
		title, hidden, saw = t, h, true
		return e
	})
	return title, hidden, saw, err
}

func decodeRender(b []byte) (string, bool, error) {
	var title, prefix string
	var parts []string
	hidden := false
	err := forFields(b, func(num int, wt protowire.Type, v uint64, raw []byte) error {
		switch num {
		case 1:
			if wt == protowire.BytesType {
				if s, ok := textOf(raw); ok {
					title = s
				}
			}
		case 4:
			if wt == protowire.VarintType {
				hidden = v != 0
			}
		case 5:
			if wt == protowire.BytesType {
				if s, ok := textOf(raw); ok {
					prefix = s
				}
			}
		case 9:
			if wt != protowire.BytesType || len(parts) >= maxProtoItems {
				return nil
			}
			s, err := titlePartText(raw)
			if err != nil {
				return err
			}
			if s != "" {
				parts = append(parts, s)
			}
		}
		return nil
	})
	if err != nil {
		return "", false, err
	}
	if title == "" {
		title = strings.Join(parts, " ")
	}
	if title == "" {
		title = prefix
	}
	return clip(title, db.MaxBubbleText), hidden, nil
}

func titlePartText(b []byte) (string, error) {
	var s string
	err := forFields(b, func(num int, wt protowire.Type, _ uint64, raw []byte) error {
		if num == 1 && wt == protowire.BytesType {
			if t, ok := textOf(raw); ok {
				s = t
			}
		}
		return nil
	})
	return s, err
}

func setGenericRender(g *Generic, hidden bool, title string) {
	g.Result = &struct {
		StepRenderInfo *struct {
			Hidden bool   `json:"hidden"`
			Title  string `json:"title"`
		} `json:"stepRenderInfo"`
	}{
		StepRenderInfo: &struct {
			Hidden bool   `json:"hidden"`
			Title  string `json:"title"`
		}{Hidden: hidden, Title: title},
	}
}
