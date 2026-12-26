package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

const claudeUsage = `usage:
  tether claude status | models
  tether claude list [--limit N] [--workspace DIR]
  tether claude read --conversation ID [--after ROWID] [--limit N]
  tether claude new --workspace DIR --prompt TEXT|- [--model ID] [--effort LEVEL]
  tether claude send --conversation ID [--model ID] [--effort LEVEL] TEXT...|-
  tether claude stop --conversation ID --turn TURN_ID
  tether claude answer --conversation ID --request ID (--option accept|decline | --answers JSON | --dismiss)
Read shows the running turn and pending requests. Questions take an array of
{"option_ids":["1"],"text":""}. Use "tether execution claude manual" on the
computer to require interactive decisions for operations not already allowed.
`

func cmdClaude(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, claudeUsage)
		return 2
	}
	verb := args[0]
	flags := newCLIFlags("claude "+verb, stderr)
	actions := map[string]string{"list": "conversations.list", "status": "status", "models": "models", "read": "conversation.read", "send": "conversation.send", "new": "conversation.new", "stop": "conversation.interrupt", "answer": "interaction.respond"}
	if actions[verb] == "" {
		fmt.Fprint(stderr, claudeUsage)
		return 2
	}
	var id, workspace, model, effort, turn, request, option, answers, prompt string
	var after int64
	var limit int
	var dismiss bool
	switch verb {
	case "send", "read", "stop", "answer":
		flags.fs.StringVar(&id, "conversation", "", "conversation id")
	}
	if verb == "new" || verb == "send" {
		flags.fs.StringVar(&model, "model", "", "Claude alias or Magpie provider/model")
		flags.fs.StringVar(&effort, "effort", "", "supported reasoning effort")
	}
	if verb == "list" || verb == "new" {
		flags.fs.StringVar(&workspace, "workspace", "", "project directory")
	}
	if verb == "list" || verb == "read" {
		flags.fs.IntVar(&limit, "limit", 20, "result limit")
	}
	switch verb {
	case "new":
		flags.fs.StringVar(&prompt, "prompt", "", "first message or -")
	case "read":
		flags.fs.Int64Var(&after, "after", 0, "start after row")
	case "stop":
		flags.fs.StringVar(&turn, "turn", "", "running turn id")
	case "answer":
		flags.fs.StringVar(&request, "request", "", "request id")
		flags.fs.StringVar(&option, "option", "", "accept or decline once")
		flags.fs.StringVar(&answers, "answers", "", "question responses")
		flags.fs.BoolVar(&dismiss, "dismiss", false, "dismiss a question")
	}
	build := func(rest []string) (string, any, error) {
		if verb != "send" && len(rest) > 0 {
			return "", nil, errors.New(claudeUsage)
		}
		payload := map[string]any{}
		if verb == "send" || verb == "read" || verb == "answer" || verb == "stop" {
			if id == "" {
				return "", nil, errors.New("--conversation required")
			}
			payload["id"] = id
		}
		switch verb {
		case "list":
			payload["limit"], payload["workspace"] = limit, workspace
		case "read":
			payload["limit"], payload["after_rowid"] = limit, after
		case "new", "send":
			var text string
			var err error
			if verb == "new" {
				if workspace == "" || prompt == "" {
					return "", nil, errors.New("--workspace and --prompt required")
				}
				payload["workspace"] = workspace
				text, err = textArg([]string{prompt}, stdin)
			} else {
				text, err = messageArg(flags, rest, stdin)
			}
			if err != nil {
				return "", nil, err
			}
			payload["text"], payload["model"], payload["effort"] = text, model, effort
		case "stop":
			if turn == "" {
				return "", nil, errors.New("--turn required")
			}
			payload["turn_id"] = turn
		case "answer":
			if request == "" {
				return "", nil, errors.New("--request required")
			}
			payload["tool_call_id"] = request
			switch {
			case (option == "accept" || option == "decline") && answers == "" && !dismiss:
				payload["option_id"] = option
			case option == "" && !dismiss && strings.HasPrefix(strings.TrimSpace(answers), "[") && json.Valid([]byte(answers)):
				payload["answers"] = json.RawMessage(answers)
			case dismiss && option == "" && answers == "":
				payload["dismiss"] = true
			default:
				return "", nil, errors.New("choose --option accept|decline, --answers JSON or --dismiss")
			}
		}
		return "claude." + actions[verb], payload, nil
	}
	return cliRun("claude "+verb, flags, args[1:], stdout, stderr, build, func(out io.Writer, result json.RawMessage) {
		if verb == "list" {
			printListText(out, result)
			return
		}
		printAnswer(out, result, true, nil)
	})
}
