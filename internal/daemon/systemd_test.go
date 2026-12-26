package daemon

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSystemdUserUnit(tester *testing.T) {
	unit, err := SystemdUserUnit(`/home/user name/bin/tether`, `/home/user name/100%/$CONFIG/"node".toml`)
	if err != nil {
		tester.Fatal(err)
	}
	for _, want := range []string{`ExecStart="/home/user name/bin/tether" daemon --config "/home/user name/100%%/$$CONFIG/\"node\".toml"`, "Type=exec", "UMask=0077", "WantedBy=default.target"} {
		if !strings.Contains(unit, want) {
			tester.Fatalf("missing %q in %s", want, unit)
		}
	}
	for _, invalid := range []string{"relative", "/tmp/bad\nunit", "/tmp/bad\x00unit"} {
		if _, err := SystemdUserUnit(invalid, "/tmp/config"); err == nil {
			tester.Fatalf("accepted %q", invalid)
		}
	}
	tester.Setenv("XDG_CONFIG_HOME", tester.TempDir())
	path, err := SystemdUserPath()
	if err != nil || filepath.Base(path) != "tether-daemon.service" {
		tester.Fatalf("path %q error %v", path, err)
	}
}
