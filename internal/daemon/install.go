package daemon

import (
	"bytes"
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// WindowsSnippet is a Task Scheduler definition plus the commands that
// register it: start at logon in the user's session, no time limit, one
// instance, restart on failure.
type WindowsSnippet struct {
	XML      string
	Register string
}

// WindowsTask renders the scheduled task for `tether daemon`.
func WindowsTask(exe, configPath string) (WindowsSnippet, error) {
	args := "daemon --background --config " + quoteWin(configPath)
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="UTF-16"?>
<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>tether daemon: keeps tether node running</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <Enabled>true</Enabled>
    </LogonTrigger>
  </Triggers>
  <Principals>
    <Principal id="Author">
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <AllowHardTerminate>true</AllowHardTerminate>
    <StartWhenAvailable>true</StartWhenAvailable>
    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>
    <IdleSettings>
      <StopOnIdleEnd>false</StopOnIdleEnd>
      <RestartOnIdle>false</RestartOnIdle>
    </IdleSettings>
    <AllowStartOnDemand>true</AllowStartOnDemand>
    <Enabled>true</Enabled>
    <Hidden>false</Hidden>
    <RunOnlyIfIdle>false</RunOnlyIfIdle>
    <WakeToRun>false</WakeToRun>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
    <Priority>7</Priority>
    <RestartOnFailure>
      <Interval>PT1M</Interval>
      <Count>999</Count>
    </RestartOnFailure>
  </Settings>
  <Actions Context="Author">
    <Exec>
      <Command>`)
	if err := xml.EscapeText(&b, []byte(exe)); err != nil {
		return WindowsSnippet{}, err
	}
	b.WriteString("</Command>\n      <Arguments>")
	if err := xml.EscapeText(&b, []byte(args)); err != nil {
		return WindowsSnippet{}, err
	}
	b.WriteString("</Arguments>\n    </Exec>\n  </Actions>\n</Task>\n")
	file := filepath.Join(filepath.Dir(configPath), "tether-daemon.xml")
	register := fmt.Sprintf(`# PowerShell: save the task definition as UTF-16 and register it
$xml = @'
%s'@
$xml | Out-File -Encoding Unicode %s
schtasks /Create /TN "tether daemon" /XML %s /F
schtasks /Run /TN "tether daemon"
`, b.String(), quoteWin(file), quoteWin(file))
	return WindowsSnippet{XML: b.String(), Register: register}, nil
}

// LaunchdSnippet is a LaunchAgent plist (RunAtLoad + KeepAlive) and the
// command that loads it.
type LaunchdSnippet struct {
	Path  string
	Plist string
	Load  string
}

// LaunchdPlist renders the LaunchAgent for `tether daemon`.
func LaunchdPlist(exe, configPath, stateDir string) (LaunchdSnippet, error) {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	out := filepath.ToSlash(filepath.Join(stateDir, "daemon.out.log"))
	plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key>
	<string>tether.daemon</string>
	<key>ProgramArguments</key>
	<array>
		<string>` + esc(exe) + `</string>
		<string>daemon</string>
		<string>--config</string>
		<string>` + esc(configPath) + `</string>
	</array>
	<key>RunAtLoad</key>
	<true/>
	<key>KeepAlive</key>
	<true/>
	<key>ProcessType</key>
	<string>Interactive</string>
	<key>StandardOutPath</key>
	<string>` + esc(out) + `</string>
	<key>StandardErrorPath</key>
	<string>` + esc(out) + `</string>
</dict>
</plist>
`
	path := "~/Library/LaunchAgents/tether.daemon.plist"
	load := "launchctl bootstrap gui/$(id -u) " + strings.Replace(path, "~", "$HOME", 1)
	return LaunchdSnippet{Path: path, Plist: plist, Load: load}, nil
}

// LaunchdPath is the LaunchAgent file on this computer
// (~/Library/LaunchAgents/tether.daemon.plist).
func LaunchdPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("home directory: %w", err)
	}
	return filepath.Join(home, "Library", "LaunchAgents", "tether.daemon.plist"), nil
}

func quoteWin(s string) string { return `"` + s + `"` }
