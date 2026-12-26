package relaysetup

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestRelaySetupCheckReadOnly(tester *testing.T) {
	root := tester.TempDir()
	path := filepath.Join(root, "relay.toml")
	if err := os.WriteFile(path, relayTOML("relay.example.com", 7430), 0o600); err != nil {
		tester.Fatal(err)
	}
	for _, online := range []bool{true, false} {
		runner := &sysRunner{t: tester, active: map[string]bool{"tether-relay": online}}
		checks := checkWith(path, Options{Runner: runner, Get: func(context.Context, string) (int, error) {
			if !online {
				return 0, errors.New("offline")
			}
			return http.StatusOK, nil
		}})
		if len(checks) != 4 {
			tester.Fatalf("unexpected checks: %+v", checks)
		}
		for _, check := range checks[1:] {
			if check.OK != online {
				tester.Fatalf("incorrect result: %+v", check)
			}
		}
		if len(runner.calls) != 1 || runner.calls[0].args != "is-active tether-relay" {
			tester.Fatal("check changed services")
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 1 {
		tester.Fatal("check wrote files")
	}
}
