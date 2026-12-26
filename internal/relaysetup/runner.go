package relaysetup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Command is one program setup runs. Args are separate words, never a
// shell line. Attach means the program uses the caller's terminal, which
// is how `cloudflared tunnel login` shows its authorization link. Env
// replaces named variables in the child's environment; an empty Env
// leaves the environment alone. cloudflared is given HOME so `sudo -E`
// does not send its certificate to the invoking user's home.
type Command struct {
	Path   string
	Args   []string
	Env    []string
	Attach bool
}

// Result is the captured output of a command. Attach leaves it empty
// because the output went to the terminal.
type Result struct {
	Stdout string
	Stderr string
}

// Runner runs commands. Tests supply one that never touches the real
// system; the default runs them.
type Runner interface {
	Run(ctx context.Context, c Command) (Result, error)
}

type execRunner struct{}

func (execRunner) Run(ctx context.Context, c Command) (Result, error) {
	limit := 60 * time.Second
	if c.Attach {
		limit = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Path, c.Args...)
	if len(c.Env) > 0 {
		cmd.Env = mergeEnv(os.Environ(), c.Env)
	}
	var stdout, stderr bytes.Buffer
	if c.Attach {
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
	} else {
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
	}
	err := cmd.Run()
	return Result{Stdout: stdout.String(), Stderr: stderr.String()}, err
}

// mergeEnv returns base with each key in extra replaced, or appended when
// the key was absent. The child sees the extra value: the first entry for
// a key is the one libc returns.
func mergeEnv(base, extra []string) []string {
	out := append([]string(nil), base...)
	for _, e := range extra {
		key, _, ok := strings.Cut(e, "=")
		if !ok || key == "" {
			continue
		}
		prefix := key + "="
		replaced := false
		for i, cur := range out {
			if strings.HasPrefix(cur, prefix) {
				out[i] = e
				replaced = true
				break
			}
		}
		if !replaced {
			out = append(out, e)
		}
	}
	return out
}

func defaultGet(ctx context.Context, rawURL string) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0, err
	}
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy: nil, // a server install checks the relay directly
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			if req.URL.Host != via[0].URL.Host {
				return errors.New("redirects off the relay host")
			}
			return nil
		},
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	return resp.StatusCode, nil
}
