// Package launchtest provides a fake Cursor for tests. The test binary copies
// itself under a temporary name; started with TETHER_FAKE_CURSOR=1 it records
// its arguments, then stays up while it holds --remote-debugging-port, or
// the test asked for StayUp (a "main" instance), or exits at once (a
// forwarding second instance), like Cursor's single-instance behaviour.
// Tests never touch a real Cursor.
package launchtest

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

const (
	envFake = "TETHER_FAKE_CURSOR"
	envLog  = "TETHER_FAKE_CURSOR_LOG"
	envStay = "TETHER_FAKE_CURSOR_STAY"
)

// Call is one recorded start of the fake.
type Call struct {
	PID               int      `json:"pid"`
	Args              []string `json:"args"`
	ElectronRunAsNode string   `json:"electron_run_as_node"`
}

// MaybeRun turns the process into the fake when asked to; call it first in
// TestMain. It never returns in fake mode.
func MaybeRun() {
	if os.Getenv(envFake) != "1" {
		return
	}
	call := Call{PID: os.Getpid(), Args: os.Args[1:], ElectronRunAsNode: os.Getenv("ELECTRON_RUN_AS_NODE")}
	if f, err := os.OpenFile(os.Getenv(envLog), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		line, _ := json.Marshal(call)
		_, _ = f.Write(append(line, '\n'))
		_ = f.Close()
	}
	stay := os.Getenv(envStay) == "1"
	for _, a := range call.Args {
		stay = stay || strings.HasPrefix(a, "--remote-debugging-port=")
	}
	if stay {
		// stay up until the test drops the stop file (bounded, so a failed
		// test cannot leak it)
		stop := filepath.Join(filepath.Dir(os.Getenv(envLog)), stopFile)
		for deadline := time.Now().Add(2 * time.Minute); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
			if _, err := os.Stat(stop); err == nil {
				break
			}
		}
	}
	os.Exit(0)
}

// StayUp makes every later start of the fake a main instance that stays up,
// with or without --remote-debugging-port (Cursor's debug port is off by
// default). Call it after Install.
func StayUp(t testing.TB) {
	t.Helper()
	t.Setenv(envStay, "1")
}

const stopFile = "stop"

// Install copies the running test binary into a temp dir as the fake Cursor
// and sets the environment so processes started by this test run as the
// fake. Every recorded fake still alive is killed before the dir is removed.
func Install(t testing.TB) (exe, log string) {
	t.Helper()
	dir := t.TempDir()
	name := "Cursor"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	exe = filepath.Join(dir, name)
	log = filepath.Join(dir, "calls.jsonl")
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := copyFile(self, exe); err != nil {
		t.Fatal(err)
	}
	// Run the copy once so a virus scanner looks at the new binary now, not
	// inside the timed part of a test.
	warm := exec.Command(exe, "--fake-warmup")
	warm.Env = append(os.Environ(), envFake+"=1", envLog+"="+filepath.Join(dir, "warmup.jsonl"), envStay+"=")
	if err := warm.Run(); err != nil {
		t.Fatalf("fake cursor warm-up: %v", err)
	}
	t.Setenv(envFake, "1")
	t.Setenv(envLog, log)
	t.Cleanup(func() {
		// Fakes exit on their own when the stop file appears; nothing is
		// killed by pid, which could hit an unrelated process after reuse.
		_ = os.WriteFile(filepath.Join(dir, stopFile), nil, 0o600)
		time.Sleep(400 * time.Millisecond)
	})
	return exe, log
}

// Calls reads the recorded starts, oldest first.
func Calls(t testing.TB, log string) []Call {
	t.Helper()
	f, err := os.Open(log)
	if err != nil {
		return nil
	}
	defer f.Close()
	var out []Call
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var c Call
		if json.Unmarshal(sc.Bytes(), &c) == nil {
			out = append(out, c)
		}
	}
	return out
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
