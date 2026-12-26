package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const autoResumeUsage = `usage:
  tether auto-resume on|off [--question-wait DUR]   (DUR: 0 never skips a question, else 1m to 24h)
  tether auto-resume status
`

// cmdAutoResume turns this computer's auto-resume on or off, or shows it
// (policy.set / policy.get). On, a Cursor conversation that stops mid-turn
// or on an error Cursor can recover from is resumed: Cursor's own Resume
// first, else 继续. A question left unanswered is left alone unless
// --question-wait is a positive duration. Flags may come before or after the verb.
func cmdAutoResume(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("auto-resume", stderr)
	wait := c.fs.String("question-wait", "", "with on or off: how long a Cursor question may go unanswered before it is skipped (0: never, the default; else 1m–24h, such as 10m)")
	if err := c.fs.Parse(args); err != nil {
		return 2
	}
	verb := ""
	if rest := c.fs.Args(); len(rest) > 0 {
		verb = rest[0]
		if err := c.fs.Parse(rest[1:]); err != nil {
			return 2
		}
	}
	build := func(rest []string) (string, any, error) {
		if len(rest) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", rest[0])
		}
		switch verb {
		case "status":
			if *wait != "" {
				return "", nil, errors.New("--question-wait goes with on or off")
			}
			return "policy.get", nil, nil
		case "on", "off":
			a := map[string]any{"auto_resume": verb == "on"}
			if *wait != "" {
				a["question_wait"] = *wait
			}
			return "policy.set", a, nil
		}
		return "", nil, errors.New("want on, off or status\n" + autoResumeUsage)
	}
	return cliExec("auto-resume", c, stdout, stderr, build, func(w io.Writer, res json.RawMessage) {
		var st struct {
			AutoResume    bool   `json:"auto_resume"`
			QuestionWait  string `json:"question_wait"`
			Recoveries24h int    `json:"recoveries_24h"`
		}
		_ = json.Unmarshal(res, &st)
		state, questions := "off", "unanswered questions are never skipped"
		if st.AutoResume {
			state = "on"
		}
		if st.QuestionWait != "" && st.QuestionWait != "0" {
			questions = "unanswered questions are skipped after " + printable(st.QuestionWait)
		}
		fmt.Fprintf(w, "auto-resume %s; %s; %d automatic recoveries in the last 24 hours\n", state, questions, st.Recoveries24h)
	})
}
