package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const downloadTimeout = 10 * time.Minute

// Command runs a program. env nil inherits the process environment.
// Tests substitute it so nothing here executes the real binary.
type Command func(ctx context.Context, name string, args []string, env []string) ([]byte, error)

// DefaultCommand is exec.CommandContext. A non-zero exit is an error and
// the output is still returned.
func DefaultCommand(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	if env != nil {
		cmd.Env = env
	}
	return cmd.Output()
}

// ApplyRequest is one install. Exe is the binary to replace (tests set it;
// production uses CurrentExe). Run probes the downloaded file and, on
// macOS, signs it. Client downloads it.
type ApplyRequest struct {
	Exe      string
	Base     string
	File     File
	Serial   int64
	Version  string
	From     string // the version being replaced
	State    string // update.json
	Identity string // macOS codesign identity; ignored elsewhere
	Run      Command
	Client   *http.Client
	Now      time.Time
	// KeepPrev is accepted for callers, but Swap uses the pending record
	// in State: when that serial is not this process, .prev is the running
	// binary and must not be replaced. An unreadable State refuses the swap.
	KeepPrev bool
}

// Apply downloads File from Base, checks its size and sha256, optionally
// signs it, probes `<exe>.new version --json`, and swaps it into place.
// It then writes pending. It does not wait for an idle machine and it
// does not exit: the caller does.
func Apply(ctx context.Context, r ApplyRequest) error {
	if r.Run == nil {
		r.Run = DefaultCommand
	}
	if r.Now.IsZero() {
		r.Now = time.Now()
	}
	exe := r.Exe
	if exe == "" {
		var err error
		exe, err = CurrentExe()
		if err != nil {
			return errProbe
		}
	}
	st, err := Load(r.State)
	if err != nil {
		return errUnreadable
	}
	if r.Serial <= 0 {
		return errStale
	}
	if cur := CurrentSerial(); cur > 0 && r.Serial <= cur {
		return errStale
	}
	if st.Pending != nil && r.Serial <= st.Pending.Serial {
		return errStale
	}
	keepPrev := st.Pending != nil && st.Pending.Serial != CurrentSerial()
	if keepPrev {
		if _, err := os.Stat(exe + ".prev"); err != nil {
			return errDown
		}
	}
	fresh := exe + ".new"
	if err := download(ctx, prepare(r.Client), r.Base, r.File, fresh); err != nil {
		_ = os.Remove(fresh)
		return err
	}
	if r.Identity != "" && runtime.GOOS == "darwin" {
		if _, err := r.Run(ctx, "/usr/bin/codesign", []string{"--force", "--sign", r.Identity, fresh}, nil); err != nil {
			_ = os.Remove(fresh)
			return errSign
		}
		if _, err := r.Run(ctx, "/usr/bin/codesign", []string{"--verify", fresh}, nil); err != nil {
			_ = os.Remove(fresh)
			return errSign
		}
	}
	if err := probe(ctx, r.Run, fresh, r.Serial); err != nil {
		_ = os.Remove(fresh)
		return err
	}
	if err := Swap(exe, keepPrev); err != nil {
		_ = os.Remove(fresh)
		return errDown
	}
	return SetPending(r.State, Pending{Serial: r.Serial, FromVersion: r.From, At: Stamp(r.Now)})
}

func download(ctx context.Context, client *http.Client, base string, f File, dest string) error {
	if !releaseNameOK(f.Name) {
		return errDown
	}
	u, err := url.Parse(base)
	if err != nil || !AllowedURL(u) {
		return errDown
	}
	ref, err := url.Parse(f.Name)
	if err != nil || ref.IsAbs() || ref.Host != "" || strings.ContainsAny(f.Name, `/\`) {
		return errDown
	}
	dl := u.ResolveReference(ref)
	if !AllowedURL(dl) {
		return errDown
	}
	ctx, cancel := context.WithTimeout(ctx, downloadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, dl.String(), nil)
	if err != nil {
		return errDown
	}
	res, err := client.Do(req)
	if err != nil {
		return errNetwork
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errNetwork
	}
	_ = os.Remove(dest)
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o755)
	if err != nil {
		return errDown
	}
	h := sha256.New()
	n, copyErr := io.Copy(out, io.TeeReader(io.LimitReader(res.Body, f.Size+1), h))
	closeErr := out.Close()
	if copyErr != nil || closeErr != nil || n != f.Size || hex.EncodeToString(h.Sum(nil)) != f.SHA256 {
		_ = os.Remove(dest)
		if copyErr != nil {
			return errNetwork
		}
		return errDown
	}
	return nil
}

func releaseNameOK(name string) bool {
	key := platformOfName(name)
	return key != "" && platKey.MatchString(key) && validName(key, name)
}

func platformOfName(name string) string {
	name = trimExe(name)
	const p = "tether-"
	if len(name) <= len(p) || name[:len(p)] != p {
		return ""
	}
	return name[len(p):]
}

func trimExe(name string) string {
	if len(name) > 4 && name[len(name)-4:] == ".exe" {
		return name[:len(name)-4]
	}
	return name
}

func probe(ctx context.Context, run Command, path string, serial int64) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out, err := run(ctx, path, []string{"version", "--json"}, probeEnv())
	if err != nil {
		return errProbe
	}
	var v struct {
		Serial int64 `json:"serial"`
	}
	if json.Unmarshal(out, &v) != nil || v.Serial != serial {
		return errProbe
	}
	return nil
}

func probeEnv() []string {
	env := make([]string, 0, 4)
	if h := os.Getenv("HOME"); h != "" {
		env = append(env, "HOME="+h)
	}
	if p := os.Getenv("PATH"); p != "" {
		env = append(env, "PATH="+p)
	}
	if runtime.GOOS == "windows" {
		if u := os.Getenv("USERPROFILE"); u != "" {
			env = append(env, "USERPROFILE="+u)
		}
		if s := os.Getenv("SystemRoot"); s != "" {
			env = append(env, "SystemRoot="+s)
		}
	}
	return env
}

// CurrentExe is this process's executable with symlinks resolved.
func CurrentExe() (string, error) {
	p, err := os.Executable()
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(p)
}

// RestorePrev puts <exe>.prev back at exe when exe is missing. A present
// exe is left where it is. This is the recovery for a Windows swap that
// died between its two renames.
func RestorePrev(exe string) error {
	if _, err := os.Stat(exe); err == nil {
		return nil
	} else if !os.IsNotExist(err) {
		return err
	}
	if _, err := os.Stat(exe + ".prev"); err != nil {
		return err
	}
	return os.Rename(exe+".prev", exe)
}

// Rollback puts <exe>.prev back as <exe>. The copy that was running is
// removed after the previous one is in place. When exe is already gone
// and .prev is the old file, .prev is moved back.
func Rollback(exe string) error {
	if _, err := os.Stat(exe); err != nil {
		if os.IsNotExist(err) {
			return RestorePrev(exe)
		}
		return err
	}
	prev, bad := exe+".prev", exe+".bad"
	if _, err := os.Stat(prev); err != nil {
		return err
	}
	_ = os.Remove(bad)
	if err := os.Rename(exe, bad); err != nil {
		return err
	}
	if err := os.Rename(prev, exe); err != nil {
		_ = os.Rename(bad, exe)
		return err
	}
	// the previous binary is back; a running .bad cannot be removed on Windows
	_ = os.Remove(bad)
	return nil
}
