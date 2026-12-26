package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
)

func SystemdUserUnit(exe, configPath string) (string, error) {
	for _, path := range []string{exe, configPath} {
		if !filepath.IsAbs(path) || strings.IndexFunc(path, unicode.IsControl) >= 0 {
			return "", fmt.Errorf("systemd requires absolute paths without control characters")
		}
	}
	quote := func(value string) string {
		return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "$", "$$").Replace(value) + `"`
	}
	return "[Unit]\nDescription=tether daemon\nAfter=network.target\n\n[Service]\nType=exec\nExecStart=" + quote(exe) + " daemon --config " + quote(configPath) + "\nRestart=on-failure\nRestartSec=3\nUMask=0077\n\n[Install]\nWantedBy=default.target\n", nil
}

func SystemdUserPath() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("home directory: %w", err)
		}
		base = filepath.Join(home, ".config")
	}
	if !filepath.IsAbs(base) {
		return "", fmt.Errorf("XDG_CONFIG_HOME must be absolute")
	}
	return filepath.Join(base, "systemd", "user", "tether-daemon.service"), nil
}
