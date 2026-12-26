package claude

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/procgroup"
)

type Client struct {
	Home   string
	CLI    string
	Magpie string
}

func New(home, cli, magpie string) Client {
	user, _ := os.UserHomeDir()
	if home == "" {
		home = os.Getenv("CLAUDE_CONFIG_DIR")
	}
	if home == "" && user != "" {
		home = filepath.Join(user, ".claude")
	}
	find := func(path, name string) string {
		if path != "" {
			if !filepath.IsAbs(path) {
				return ""
			}
			resolved, _ := exec.LookPath(path)
			return resolved
		}
		for _, base := range []string{filepath.Join(user, ".local", "bin"), "/opt/homebrew/bin", "/usr/local/bin", ""} {
			if resolved, err := exec.LookPath(filepath.Join(base, name)); err == nil && filepath.IsAbs(resolved) {
				return resolved
			}
		}
		return ""
	}
	return Client{home, find(cli, "claude"), find(magpie, "magpie")}
}

type Model struct {
	ID      string   `json:"id"`
	Display string   `json:"display"`
	Efforts []string `json:"efforts,omitempty"`
}

var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}
var providerModel = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,79}/[a-zA-Z0-9][a-zA-Z0-9_.:+-]{0,127}$`)

func parseModels(raw string) []Model {
	var models []Model
	seen := map[string]bool{}
	for _, line := range strings.Split(raw, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 1 || !providerModel.MatchString(parts[0]) || seen[parts[0]] {
			continue
		}
		id := parts[0]
		seen[id] = true
		parts = parts[1:]
		var efforts []string
		if len(parts) > 0 {
			for _, choice := range strings.Split(parts[len(parts)-1], "/") {
				if slices.Contains(effortLevels, choice) && !slices.Contains(efforts, choice) {
					efforts = append(efforts, choice)
				}
			}
			if len(efforts) > 0 || parts[len(parts)-1] == "none" {
				parts = parts[:len(parts)-1]
			}
		}
		provider, name, _ := strings.Cut(id, "/")
		if len(parts) > 0 {
			name = short(strings.Join(parts, " "), 100)
		}
		models = append(models, Model{id, name + " · Magpie / " + provider, efforts})
		if len(models) == 512 {
			break
		}
	}
	return models
}

func supports(models []Model, id, effort string) bool {
	for _, model := range models {
		if model.ID == id {
			return effort == "" || slices.Contains(model.Efforts, effort)
		}
	}
	return false
}

func (client Client) command(ctx context.Context, exe string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Env = append(os.Environ(), "CLAUDE_CONFIG_DIR="+client.Home, "NO_COLOR=1", "DISABLE_AUTOUPDATER=1", "PATH="+filepath.Dir(client.CLI)+string(os.PathListSeparator)+os.Getenv("PATH"))
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

var ErrUnavailable = errors.New("Claude Code unavailable")
var ErrModel = errors.New("Claude Code model or effort unavailable")
var ErrActive = errors.New("Claude Code session active or status unknown")

func (client Client) query(ctx context.Context, exe string, args ...string) ([]byte, error) {
	query, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := client.command(query, exe, args...)
	group := procgroup.New(cmd)
	cmd.Cancel = func() error { group.Kill(); return nil }
	stdout, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, ErrUnavailable
	}
	defer group.Release()
	if group.Attach(cmd) != nil {
		group.Kill()
		_ = cmd.Wait()
		return nil, ErrUnavailable
	}
	stop := context.AfterFunc(query, func() { _ = stdout.Close() })
	defer stop()
	data, err := io.ReadAll(io.LimitReader(stdout, 1<<20))
	if err != nil || len(data) >= 1<<20 {
		cancel()
	}
	if cmd.Wait() != nil || query.Err() != nil || err != nil || len(data) >= 1<<20 {
		return nil, ErrUnavailable
	}
	return data, nil
}

func (client Client) Models(ctx context.Context) []Model {
	models := []Model{{"default", "Claude Code 默认", nil}, {"sonnet", "Claude Sonnet", effortLevels}, {"opus", "Claude Opus", effortLevels}, {"haiku", "Claude Haiku", nil}}
	if client.Magpie != "" {
		raw, err := client.query(ctx, client.Magpie, "models", "claude")
		if err == nil {
			models = append(models, parseModels(string(raw))...)
		}
	}
	return models
}

func (client Client) Idle(ctx context.Context, id string) bool {
	if !ValidID(id) {
		return false
	}
	data, err := client.query(ctx, client.CLI, "agents", "--json")
	var sessions []struct {
		SessionID string `json:"sessionId"`
		Snake     string `json:"session_id"`
		ID        string `json:"id"`
	}
	if err != nil || json.Unmarshal(data, &sessions) != nil || sessions == nil {
		return false
	}
	for _, session := range sessions {
		if session.SessionID == id || session.Snake == id || session.ID == id || !ValidID(session.SessionID) && !ValidID(session.Snake) && !ValidID(session.ID) {
			return false
		}
	}
	return true
}
