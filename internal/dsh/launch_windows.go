//go:build windows

package dsh

import (
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
)

// Launch starts DSH's executable and leaves it running.
func Launch(executable string) error {
	if executable == "" || !strings.EqualFold(filepath.Ext(executable), ".exe") {
		return errors.New("dsh: no executable to start")
	}
	cmd := exec.Command(executable)
	cmd.Dir = filepath.Dir(executable)
	if err := cmd.Start(); err != nil {
		return err
	}
	go func() { _ = cmd.Wait() }()
	return nil
}
