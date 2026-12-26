//go:build windows

package dsh

import (
	"os/exec"
	"path/filepath"
	"strings"
)

// AppRunning reports whether executable's process is already running.
// It never starts the executable. An empty path is not running.
func AppRunning(executable string) bool {
	base := filepath.Base(executable)
	if base == "" || base == "." || base == string(filepath.Separator) {
		return false
	}
	if strings.EqualFold(filepath.Ext(base), ".app") {
		return false
	}
	filter := "IMAGENAME eq " + base
	if strings.ContainsAny(base, " \t\"") {
		filter = `IMAGENAME eq "` + strings.ReplaceAll(base, `"`, ``) + `"`
	}
	out, err := exec.Command("tasklist", "/FO", "CSV", "/NH", "/FI", filter).Output()
	if err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(string(out)), strings.ToLower(base))
}
