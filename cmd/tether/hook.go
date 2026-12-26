package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursor/hooks"
)

// hookBudget bounds one hook invocation end to end (contract: at most 3 s).
const hookBudget = 2500 * time.Millisecond

// observeBudget bounds an observe-only hook (hooks.ObserveOnly: preToolUse,
// postToolUseFailure), which Cursor waits for around every tool call: the
// command returns this long after it started whatever is still under way,
// and the process's exit ends the rest. Starting and ending the process fit
// in what is left of 300 ms.
var observeBudget = 200 * time.Millisecond

const maxHookInput = 32 << 20

var errInputTooLarge = errors.New("hook input too large")

// hookHTTP talks to the loopback entry only; proxies never apply.
var hookHTTP = &http.Client{Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true}}

// cmdHook is what host hooks run. It always exits 0, so tether can never
// block Cursor: an observe-only hook prints nothing at all (for preToolUse,
// a permission hook, any output would take part in Cursor's decision), any
// other prints one JSON object.
func cmdHook(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "install":
			return cmdHookInstall(args[1:], stdout, stderr)
		case "status":
			return cmdHookStatus(args[1:], stdout, stderr)
		}
	}
	if event, _ := parseHookArgs(args); hooks.ObserveOnly(event) {
		observeHook(args, stdin, observeBudget)
		return 0
	}
	reply, event := runHookEvent(args, stdin, hookBudget)
	if !hooks.ObserveOnly(event) {
		_, _ = stdout.Write(reply)
	}
	return 0
}

// observeHook forwards an observe-only hook to the node and returns within
// budget whatever happens (node down, slow or failing, input that never
// ends, a panic): the forwarding runs on a goroutine of its own, and nothing
// is printed.
func observeHook(args []string, stdin io.Reader, budget time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() { _ = recover() }()
		_, _ = runHookEvent(args, stdin, budget)
	}()
	t := time.NewTimer(budget)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
}

// runHook forwards stdin to POST /local/hook and returns the node's reply, or
// {} on any failure (node down, timeout, malformed input, bad reply).
func runHook(args []string, stdin io.Reader, budget time.Duration) []byte {
	reply, _ := runHookEvent(args, stdin, budget)
	return reply
}

// runHookEvent is runHook that also names the hook, from the arguments or
// else from the payload. A payload that names an observe-only hook gets that
// hook's budget, counted from the start.
func runHookEvent(args []string, stdin io.Reader, budget time.Duration) ([]byte, string) {
	empty := []byte("{}\n")
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	event, cfgFlag := parseHookArgs(args)
	raw, err := readAllWithin(ctx, stdin, maxHookInput)
	if err != nil {
		return empty, event
	}
	payload, ok := hooks.DecodeInput(raw)
	if !ok {
		return empty, event
	}
	if event == "" {
		var probe struct {
			Name string `json:"hook_event_name"`
		}
		_ = json.Unmarshal(payload, &probe)
		event = probe.Name
		if hooks.ObserveOnly(event) {
			var stop context.CancelFunc
			ctx, stop = context.WithDeadline(ctx, start.Add(observeBudget))
			defer stop()
		}
	}
	if event == hooks.BeforeSubmitPrompt {
		// Do not send prompt text, attachments or workspace information to the node.
		var ids struct {
			Conversation string `json:"conversation_id,omitempty"`
			Session      string `json:"session_id,omitempty"`
			Generation   string `json:"generation_id,omitempty"`
		}
		if json.Unmarshal(payload, &ids) != nil {
			return empty, event
		}
		payload, _ = json.Marshal(ids)
	}
	reply := forwardHook(ctx, event, cfgFlag, payload)
	return reply, event
}

// forwardHook posts one hook to the node's loopback entry; {} on any
// failure.
func forwardHook(ctx context.Context, event, cfgFlag string, payload []byte) []byte {
	empty := []byte("{}\n")
	cfg, _, _, err := loadConfig(cfgFlag)
	if err != nil {
		return empty
	}
	tokRaw, err := os.ReadFile(cfg.LocalTokenPath())
	if err != nil {
		return empty
	}
	tok := strings.TrimSpace(string(tokRaw))
	if tok == "" {
		return empty
	}
	body, err := json.Marshal(struct {
		Event   string          `json:"event"`
		Payload json.RawMessage `json:"payload"`
	}{event, payload})
	if err != nil {
		return empty
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+cfg.Listen.Local+"/local/hook", bytes.NewReader(body))
	if err != nil {
		return empty
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := hookHTTP.Do(req)
	if err != nil {
		return empty
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return empty
	}
	reply, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	reply = bytes.TrimSpace(reply)
	if err != nil || len(reply) == 0 || reply[0] != '{' || !json.Valid(reply) {
		return empty
	}
	return append(reply, '\n')
}

// parseHookArgs takes the event name (first bare argument) and --config from
// anywhere in args; unknown flags are ignored rather than failing the hook.
func parseHookArgs(args []string) (event, cfg string) {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--config" || a == "-config":
			if i+1 < len(args) {
				cfg = args[i+1]
				i++
			}
		case strings.HasPrefix(a, "--config="):
			cfg = strings.TrimPrefix(a, "--config=")
		case strings.HasPrefix(a, "-config="):
			cfg = strings.TrimPrefix(a, "-config=")
		case strings.HasPrefix(a, "-"):
		case event == "":
			event = a
		}
	}
	return event, cfg
}

// readAllWithin reads r to EOF unless ctx ends first or limit is exceeded.
func readAllWithin(ctx context.Context, r io.Reader, limit int64) ([]byte, error) {
	type result struct {
		b   []byte
		err error
	}
	ch := make(chan result, 1)
	go func() {
		b, err := io.ReadAll(io.LimitReader(r, limit+1))
		ch <- result{b, err}
	}()
	select {
	case res := <-ch:
		if res.err != nil {
			return nil, res.err
		}
		if int64(len(res.b)) > limit {
			return nil, errInputTooLarge
		}
		return res.b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func cmdHookInstall(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hook install", flag.ContinueOnError)
	fs.SetOutput(stderr)
	print := fs.Bool("print", false, "print the hooks.json entries to add (tether never writes host hook files)")
	cfgFlag := fs.String("config", "", "node.toml to pass to every hook command")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if !*print {
		fmt.Fprintln(stderr, "tether hook install: use --print and add the printed entries to your own hooks.json")
		return 2
	}
	exe, err := os.Executable()
	if err != nil {
		fmt.Fprintf(stderr, "tether hook install: locate binary: %v\n", err)
		return 1
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	cfgPath := ""
	if *cfgFlag != "" {
		cfgPath = config.ResolvePath(*cfgFlag)
	}
	out, err := hooks.InstallSnippet(exe, cfgPath)
	if err != nil {
		fmt.Fprintf(stderr, "tether hook install: %v\n", err)
		return 1
	}
	_, _ = stdout.Write(out)
	return 0
}

// cmdHookStatus reads hooks files (never writes them) and says whether they
// have a tether entry for every hook this build registers: an install from
// before preToolUse is out of date and keeps working without it.
func cmdHookStatus(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("hook status", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var files []string
	fs.Func("file", "a hooks.json to read; repeat for several (default: Cursor's user hooks file, ~/.cursor/hooks.json)", func(v string) error {
		files = append(files, v)
		return nil
	})
	asJSON := fs.Bool("json", false, "print the report as JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(stderr, "tether hook status: unexpected argument %q\n", fs.Arg(0))
		return 2
	}
	if len(files) == 0 {
		home, err := os.UserHomeDir()
		if err != nil {
			fmt.Fprintf(stderr, "tether hook status: %v\n", err)
			return 1
		}
		files = []string{filepath.Join(home, ".cursor", "hooks.json")}
	}
	st := hooks.Check(files)
	if *asJSON {
		raw, _ := json.MarshalIndent(st, "", "  ")
		fmt.Fprintln(stdout, string(raw))
	} else {
		for _, f := range st.Files {
			switch {
			case f.Error != "":
				fmt.Fprintf(stdout, "%s: %s\n", printable(f.Path), f.Error)
			case len(f.Events) == 0:
				fmt.Fprintf(stdout, "%s: no tether entries\n", printable(f.Path))
			default:
				fmt.Fprintf(stdout, "%s: tether entries for %s\n", printable(f.Path), strings.Join(f.Events, ", "))
			}
			if len(f.FailClosed) > 0 {
				fmt.Fprintf(stdout, "  failClosed on %s: Cursor would block the agent whenever the node is down; remove it from tether's entries\n", strings.Join(f.FailClosed, ", "))
			}
		}
		const add = "from tether hook install --print to your own hooks configuration (tether never writes it)"
		switch st.State {
		case "up-to-date":
			fmt.Fprintln(stdout, "up to date")
		case "not-installed":
			fmt.Fprintln(stdout, "not installed: add the entries "+add)
		case "out-of-date":
			fmt.Fprintf(stdout, "out of date: missing %s; add those entries %s; the entries there keep working meanwhile\n", strings.Join(st.Missing, ", "), add)
		case "unsafe":
			fmt.Fprintln(stdout, "unsafe: a tether entry sets failClosed")
			if len(st.Missing) > 0 {
				fmt.Fprintf(stdout, "also missing %s\n", strings.Join(st.Missing, ", "))
			}
		}
	}
	if st.State == "up-to-date" {
		return 0
	}
	return 1
}
