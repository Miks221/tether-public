package setup

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/daemon"
)

const systemdUnit = "tether-daemon.service"

func (s Service) unitPath() (string, error) {
	if s.UnitPath != "" {
		return s.UnitPath, nil
	}
	return daemon.SystemdUserPath()
}

func (s Service) planLinux() (Plan, error) {
	if s.UID == "0" {
		return Plan{}, errors.New("install the node as your regular desktop user, without sudo; use tether setup relay for a server")
	}
	if _, err := s.runner().Run("systemctl", "--user", "show-environment"); err != nil {
		return Plan{}, errors.New("systemd user session is unavailable; sign in as the target user with systemd installed, then run tether setup again")
	}
	path, err := s.unitPath()
	if err != nil {
		return Plan{}, err
	}
	want, err := daemon.SystemdUserUnit(s.Exe, s.ConfigPath)
	if err != nil {
		return Plan{}, err
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return Plan{}, fmt.Errorf("refusing to replace non-regular service file %s", path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	got, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	if !bytes.Equal(got, []byte(want)) {
		return Plan{Summary: fmt.Sprintf("service: write %s, enable and start the current user's tether daemon", path), action: "linux-write"}, nil
	}
	enabled, enabledErr := s.runner().Run("systemctl", "--user", "is-enabled", systemdUnit)
	active, activeErr := s.runner().Run("systemctl", "--user", "is-active", systemdUnit)
	if enabledErr == nil && strings.TrimSpace(enabled) == "enabled" && activeErr == nil && strings.TrimSpace(active) == "active" {
		return Plan{Ready: true}, nil
	}
	return Plan{Summary: "service: enable and start the current user's tether daemon", action: "linux-start"}, nil
}

func (s Service) applyLinux(write bool) error {
	if write {
		path, err := s.unitPath()
		if err != nil {
			return err
		}
		body, err := daemon.SystemdUserUnit(s.Exe, s.ConfigPath)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			return err
		}
		file, err := os.CreateTemp(filepath.Dir(path), ".tether-unit-*")
		if err != nil {
			return err
		}
		defer os.Remove(file.Name())
		_, writeErr := file.WriteString(body)
		closeErr := file.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			return err
		}
		if err := os.Rename(file.Name(), path); err != nil {
			return err
		}
	}
	commands := [][]string{{"--user", "daemon-reload"}, {"--user", "enable", systemdUnit}, {"--user", "start", systemdUnit}}
	if write {
		commands[2][1] = "restart"
	}
	for _, args := range commands {
		if _, err := s.runner().Run("systemctl", args...); err != nil {
			return fmt.Errorf("systemctl %s: %w", strings.Join(args, " "), err)
		}
	}
	return nil
}
