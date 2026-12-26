package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

type streamInput struct{ bytes.Buffer }

func (input *streamInput) Close() error { return nil }

func TestExchange(t *testing.T) {
	init := `{"type":"system","subtype":"init","session_id":"` + fixtureID + `","permissionMode":"default"}` + "\n"
	result := `{"type":"result","subtype":"success","session_id":"` + fixtureID + `","is_error":false}` + "\n"
	turn := Turn{Mode: "manual", ID: fixtureID, Text: "hello"}
	for _, wire := range []string{result, init, init + strings.Replace(result, fixtureID, "other", 1), init + strings.Replace(result, "false", "true", 1), strings.Replace(init, "default", "bypassPermissions", 1) + result, init + `{"type":"control_request","request_id":"r","request":{"subtype":"can_use_tool"}}` + "\n" + result} {
		if exchange(t.Context(), turn, &streamInput{}, strings.NewReader(wire), func(Event) {}, nil) == nil {
			t.Fatal("accepted invalid turn")
		}
	}
	input := &streamInput{}
	if err := exchange(t.Context(), turn, input, strings.NewReader(init+result), func(Event) {}, nil); err != nil {
		t.Fatal(err)
	}
	if !json.Valid(bytes.TrimSpace(input.Bytes())) {
		t.Fatal("unstructured prompt")
	}
}

func TestQueryCancellation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process fixture")
	}
	script := filepath.Join(t.TempDir(), "fake")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 12 &\nwait\n"), 0700); err != nil {
		t.Fatal(err)
	}
	client := Client{CLI: script, Home: t.TempDir()}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := client.query(ctx, script); !errors.Is(err, ErrUnavailable) || time.Since(start) > 3*time.Second {
		t.Fatalf("slow cancellation %s: %v", time.Since(start), err)
	}
}

func TestPrepareMagpie(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX process fixture")
	}
	home := t.TempDir()
	script := filepath.Join(home, "magpie")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nif [ \"$1 $2\" = 'models claude' ]; then echo 'group/model  Label  low/high'; else echo '[{\"sessionId\":\""+fixtureID+"\"}]'; fi\n"), 0700); err != nil {
		t.Fatal(err)
	}
	client := Client{Home: home, CLI: script, Magpie: script}
	turn := Turn{ID: fixtureID, Mode: "manual", Text: "fixture", Workspace: home, Model: "group/model", Effort: "high"}
	cmd, err := client.prepare(t.Context(), turn)
	if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "claude run --model group/model --effort high") || strings.Contains(strings.Join(cmd.Args, " "), "fixture") {
		t.Fatal("wrong launcher")
	}
	turn.Resume = true
	if _, err := client.prepare(t.Context(), turn); !errors.Is(err, ErrActive) {
		t.Fatal("resumed active terminal")
	}
	turn.Model = "other/model"
	if _, err := client.prepare(t.Context(), turn); !errors.Is(err, ErrModel) {
		t.Fatal("unknown provider")
	}
}
