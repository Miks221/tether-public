package setup

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/Miks221/tether-public/internal/daemon"
)

// Runner runs one command and returns its combined output.
type Runner interface {
	Run(name string, args ...string) (string, error)
}

// ExecRunner runs commands on this computer.
type ExecRunner struct{}

func (ExecRunner) Run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// RecordingRunner remembers every command. PrintOut is the stdout of
// `launchctl print`; an empty PrintOut makes print fail (the service is
// not loaded). bootout fails the way it does when nothing is loaded.
// Tests use it in place of launchctl and schtasks.
type RecordingRunner struct {
	Cmds     []string
	PrintOut string
	PrintErr error
	// BootstrapFails is how many launchctl bootstrap calls fail with
	// "Bootstrap failed: 5: Input/output error" before one succeeds.
	BootstrapFails int
}

func (r *RecordingRunner) Run(name string, args ...string) (string, error) {
	line := strings.Join(append([]string{name}, args...), " ")
	r.Cmds = append(r.Cmds, line)
	if len(args) > 0 && args[0] == "print" {
		if r.PrintErr != nil {
			return r.PrintOut, r.PrintErr
		}
		if r.PrintOut == "" {
			return "", errors.New("not loaded")
		}
		return r.PrintOut, nil
	}
	if len(args) > 0 && args[0] == "bootout" {
		return "", errors.New("not loaded")
	}
	if len(args) > 0 && args[0] == "bootstrap" && r.BootstrapFails > 0 {
		r.BootstrapFails--
		return "Bootstrap failed: 5: Input/output error", errors.New("bootstrap failed")
	}
	return "", nil
}

// Plan is what installing the service would change.
type Plan struct {
	Ready       bool
	Unsupported bool
	Summary     string
	action      string
}

const (
	actWriteBoot = "write-boot"
	actBoot      = "boot"
	actKick      = "kick"
	actWinCreate = "win-create"
	actWinRun    = "win-run"
)

// Service installs the startup service for one OS. Paths and Runner are
// injected so a test never calls the real launchctl or schtasks.
type Service struct {
	GOOS       string
	UID        string
	Exe        string
	ConfigPath string
	StateDir   string
	PlistPath  string // empty: daemon.LaunchdPath
	XMLPath    string // empty: <StateDir>/tether-daemon.xml
	UnitPath   string
	Runner     Runner
	// Pause waits between launchctl bootstrap retries. Nil uses time.Sleep.
	Pause func(time.Duration)
}

// Plan compares the on-disk definition with the one this build would
// write, and asks the service manager whether it is loaded.
func (s Service) Plan() (Plan, error) {
	switch s.GOOS {
	case "darwin":
		return s.planDarwin()
	case "windows":
		return s.planWindows()
	case "linux":
		return s.planLinux()
	default:
		return Plan{Unsupported: true, Summary: "service: this OS has no startup service. Run `tether daemon` in a session that stays up, then run `tether setup` again."}, nil
	}
}

// Apply carries out Plan. A ready or unsupported plan does nothing.
// launchctl bootout's error is ignored: the service is often not loaded.
func (s Service) Apply() error {
	plan, err := s.Plan()
	if err != nil || plan.Ready || plan.Unsupported {
		return err
	}
	switch plan.action {
	case "linux-write", "linux-start":
		return s.applyLinux(plan.action == "linux-write")
	case actKick:
		_, err = s.runner().Run("launchctl", "kickstart", s.serviceTarget())
		return err
	case actBoot:
		s.bootout()
		return s.bootstrap()
	case actWriteBoot:
		s.bootout()
		if err = s.writePlist(); err != nil {
			return err
		}
		return s.bootstrap()
	case actWinRun:
		_, err = s.runner().Run("schtasks", "/Run", "/TN", "tether daemon")
		return err
	case actWinCreate:
		if err = s.writeTask(); err != nil {
			return err
		}
		if _, err = s.runner().Run("schtasks", "/Create", "/TN", "tether daemon", "/XML", s.xmlPath(), "/F"); err != nil {
			return err
		}
		_, err = s.runner().Run("schtasks", "/Run", "/TN", "tether daemon")
		return err
	default:
		return nil
	}
}

func (s Service) planDarwin() (Plan, error) {
	path, err := s.plistPath()
	if err != nil {
		return Plan{}, err
	}
	want, err := daemon.LaunchdPlist(s.Exe, s.ConfigPath, s.StateDir)
	if err != nil {
		return Plan{}, err
	}
	got, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	same := err == nil && bytes.Equal(got, []byte(want.Plist))
	if !same {
		return Plan{Summary: fmt.Sprintf("service: write %s, load LaunchAgent tether.daemon (runs %s at login), and start it", path, s.Exe), action: actWriteBoot}, nil
	}
	loaded, running := s.darwinState()
	if loaded && running {
		return Plan{Ready: true}, nil
	}
	if loaded {
		return Plan{Summary: "service: LaunchAgent tether.daemon is loaded but not running; start it", action: actKick}, nil
	}
	return Plan{Summary: fmt.Sprintf("service: load LaunchAgent tether.daemon from %s and start it", path), action: actBoot}, nil
}

func (s Service) planWindows() (Plan, error) {
	want, err := daemon.WindowsTask(s.Exe, s.ConfigPath)
	if err != nil {
		return Plan{}, err
	}
	path := s.xmlPath()
	got, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return Plan{}, err
	}
	same := err == nil && sameTaskXML(got, want.XML)
	_, qerr := s.runner().Run("schtasks", "/Query", "/TN", "tether daemon")
	registered := qerr == nil
	if same && registered {
		return Plan{Ready: true}, nil
	}
	if same {
		return Plan{Summary: "service: start the scheduled task \"tether daemon\"", action: actWinRun}, nil
	}
	return Plan{Summary: fmt.Sprintf("service: write %s, register the scheduled task \"tether daemon\", and start it", path), action: actWinCreate}, nil
}

func (s Service) darwinState() (loaded, running bool) {
	out, err := s.runner().Run("launchctl", "print", s.serviceTarget())
	if err != nil {
		return false, false
	}
	return true, strings.Contains(out, "state = running")
}

func (s Service) bootout() {
	_, _ = s.runner().Run("launchctl", "bootout", s.serviceTarget())
}

func (s Service) writePlist() error {
	path, err := s.plistPath()
	if err != nil {
		return err
	}
	want, err := daemon.LaunchdPlist(s.Exe, s.ConfigPath, s.StateDir)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(want.Plist), 0o644)
}

func (s Service) writeTask() error {
	want, err := daemon.WindowsTask(s.Exe, s.ConfigPath)
	if err != nil {
		return err
	}
	path := s.xmlPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// schtasks /Create /XML rejects a file whose declaration says UTF-16
	// but whose bytes are UTF-8.
	return os.WriteFile(path, encodeUTF16LE(want.XML), 0o600)
}

// bootstrapTries is how many times to load the LaunchAgent. bootstrap
// immediately after bootout can fail with "Bootstrap failed: 5".
const (
	bootstrapTries = 5
	bootstrapGap   = 200 * time.Millisecond
)

func (s Service) bootstrap() error {
	var out string
	var err error
	for i := 0; i < bootstrapTries; i++ {
		if i > 0 {
			s.pause(bootstrapGap)
		}
		out, err = s.runner().Run("launchctl", "bootstrap", s.domainTarget(), s.mustPlistPath())
		if err == nil || !bootstrapIOError(out, err) {
			return err
		}
	}
	return err
}

func (s Service) pause(d time.Duration) {
	if s.Pause != nil {
		s.Pause(d)
		return
	}
	time.Sleep(d)
}

func bootstrapIOError(out string, err error) bool {
	if err == nil {
		return false
	}
	msg := out + " " + err.Error()
	return strings.Contains(msg, "Input/output error") || strings.Contains(msg, "Bootstrap failed: 5")
}

var taskEncoding = regexp.MustCompile(`(?i)(<\?xml\b[^>]*\bencoding\s*=\s*)(?:"[^"]*"|'[^']*')`)

func sameTaskXML(got []byte, want string) bool {
	return normTaskXML(decodeTaskXML(got)) == normTaskXML(want)
}

func normTaskXML(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = taskEncoding.ReplaceAllString(s, `${1}"UTF-16"`)
	return strings.TrimSpace(s)
}

func encodeUTF16LE(s string) []byte {
	u := utf16.Encode([]rune(s))
	b := make([]byte, 2+2*len(u))
	b[0], b[1] = 0xFF, 0xFE
	for i, c := range u {
		binary.LittleEndian.PutUint16(b[2+2*i:], c)
	}
	return b
}

func decodeTaskXML(b []byte) string {
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		return decodeUTF16(b[2:], binary.LittleEndian)
	}
	if len(b) >= 2 && b[0] == 0xFE && b[1] == 0xFF {
		return decodeUTF16(b[2:], binary.BigEndian)
	}
	if utf16LENoBOM(b) {
		return decodeUTF16(b, binary.LittleEndian)
	}
	return string(b)
}

func utf16LENoBOM(b []byte) bool {
	if len(b) < 4 || len(b)%2 != 0 || b[1] != 0 {
		return false
	}
	zeros, pairs := 0, len(b)/2
	for i := 1; i < len(b); i += 2 {
		if b[i] == 0 {
			zeros++
		}
	}
	return zeros*4 >= pairs*3
}

func decodeUTF16(b []byte, order binary.ByteOrder) string {
	if len(b)%2 == 1 {
		b = b[:len(b)-1]
	}
	u := make([]uint16, len(b)/2)
	for i := range u {
		u[i] = order.Uint16(b[2*i:])
	}
	return string(utf16.Decode(u))
}

func (s Service) plistPath() (string, error) {
	if s.PlistPath != "" {
		return s.PlistPath, nil
	}
	return daemon.LaunchdPath()
}

func (s Service) mustPlistPath() string {
	path, err := s.plistPath()
	if err != nil {
		return ""
	}
	return path
}

func (s Service) xmlPath() string {
	if s.XMLPath != "" {
		return s.XMLPath
	}
	return filepath.Join(s.StateDir, "tether-daemon.xml")
}

func (s Service) domainTarget() string  { return "gui/" + s.UID }
func (s Service) serviceTarget() string { return "gui/" + s.UID + "/tether.daemon" }

func (s Service) runner() Runner {
	if s.Runner != nil {
		return s.Runner
	}
	return ExecRunner{}
}

// CurrentExe is this process's executable with symlinks resolved.
func CurrentExe() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("locate tether: %w", err)
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	if abs, err := filepath.Abs(exe); err == nil {
		exe = abs
	}
	return exe, nil
}
