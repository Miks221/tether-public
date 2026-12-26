package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strings"
)

// originEnv is where an agent's shell names its conversation, innermost
// host first: a Codex run inside Cursor still carries Cursor's variable.
var originEnv = []struct{ name, host string }{
	{"CODEX_THREAD_ID", "codex"},
	{"KIRO_SESSION_ID", "kiro"},
	{"CURSOR_CONVERSATION_ID", "cursor"},
}

var originPattern = regexp.MustCompile(`^(codex|kiro|cursor|dsh|antigravity):[0-9A-Za-z][0-9A-Za-z_-]{0,127}$`)

// envAgent is the agent conversation this command runs in, as host:id, or
// "" when the environment names none.
func envAgent() string {
	for _, e := range originEnv {
		if v := strings.TrimSpace(os.Getenv(e.name)); v != "" && originPattern.MatchString(e.host+":"+v) {
			return e.host + ":" + v
		}
	}
	return ""
}

func addFromFlag(c cliCommon) *string {
	return c.fs.String("from", "", "the agent conversation asking for this one, as host:id (default: the one this shell runs in, "+
		"from $CODEX_THREAD_ID, $KIRO_SESSION_ID or $CURSOR_CONVERSATION_ID); not with a remote node")
}

// originArg is the "from" of a new conversation: none for a remote node,
// whose conversations are not this computer's.
func originArg(c cliCommon, from string) (string, error) {
	from = strings.TrimSpace(from)
	if c.target().remote() {
		if from != "" {
			return "", errors.New("--from names a conversation on this computer and cannot go with a remote node")
		}
		return "", nil
	}
	if from == "" {
		return envAgent(), nil
	}
	if !originPattern.MatchString(from) {
		return "", errors.New("--from must be host:conversation-id, host one of codex, kiro, cursor, dsh or antigravity")
	}
	return from, nil
}

func addTokenFlag(c cliCommon) *string {
	return c.fs.String("token", "", "the card's token as tether read printed it, when an agent answers for a conversation it started")
}

// tagAnswer marks an answer given from an agent's shell on this computer,
// so the node holds it to what that agent may decide.
func tagAnswer(c cliCommon, a map[string]any, token string) {
	if t := strings.TrimSpace(token); t != "" {
		a["token"] = t
	}
	if c.target().remote() {
		return
	}
	if agent := envAgent(); agent != "" {
		a["agent"] = agent
	}
}

func printAnswered(w io.Writer, res json.RawMessage) {
	var r struct {
		Answered bool `json:"answered"`
		Done     bool `json:"done"`
		Resolved bool `json:"resolved"`
	}
	_ = json.Unmarshal(res, &r)
	if (r.Answered || r.Done) && !r.Resolved {
		fmt.Fprintln(w, "answered")
		return
	}
	fmt.Fprintln(w, "already answered (on the phone or the computer, or it expired)")
}

// cmdAnswer answers a Molten approval card in a Cursor conversation.
func cmdAnswer(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("answer", stderr)
	conv := c.fs.String("conversation", "", "conversation id (required)")
	card := c.fs.String("card", "", "the card id, as tether read lists it (required)")
	action := c.fs.String("action", "", "approve or reject (required)")
	token := addTokenFlag(c)
	return cliRun("answer", c, args, stdout, stderr, func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		if *conv == "" || *card == "" {
			return "", nil, errors.New("--conversation and --card required")
		}
		if *action != "approve" && *action != "reject" {
			return "", nil, errors.New("--action must be approve or reject")
		}
		a := map[string]any{"id": *conv, "card": *card, "decision": *action}
		tagAnswer(c, a, *token)
		return "cursor.interaction.respond", a, nil
	}, printAnswered)
}

// printOriginHint tells the agent that started conv how to follow its cards.
func printOriginHint(w io.Writer, from, host, conv string) {
	if from == "" || conv == "" {
		return
	}
	read := "tether " + host + " read --conversation " + conv
	answer := "tether " + host + " answer --conversation " + conv + " ... --token T"
	if host == "cursor" {
		read = "tether read --conversation " + conv
		answer = "tether answer --conversation " + conv + " ... --token T"
	}
	fmt.Fprintf(w, "started from %s: its approval cards still reach the phone\n", printable(from))
	fmt.Fprintf(w, "  follow them with `%s`; a card it lists with a token may be answered with `%s`\n", printable(read), printable(answer))
}
