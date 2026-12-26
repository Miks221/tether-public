package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func fileOf(body []byte, name string) File {
	sum := sha256.Sum256(body)
	return File{Name: name, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

func serveBody(body []byte) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
}

func probeSerial(serial int64) Command {
	return func(ctx context.Context, name string, args []string, env []string) ([]byte, error) {
		if len(args) >= 1 && args[0] == "version" {
			return []byte(`{"version":"0.9.0","serial":` + itoa(serial) + `}`), nil
		}
		return nil, errProbe
	}
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func TestApplySwaps(t *testing.T) {
	body := []byte("new-binary")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: 4,
		Version: "0.9.0", From: "dev", State: state, Run: probeSerial(4),
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != string(body) {
		t.Fatalf("exe %q %v", got, err)
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "old-binary" {
		t.Fatalf("prev %q %v", prev, err)
	}
	if _, err := os.Stat(exe + ".new"); !os.IsNotExist(err) {
		t.Fatalf(".new still there: %v", err)
	}
	st, err := Load(state)
	if err != nil || st.Pending == nil || st.Pending.Serial != 4 || st.Pending.FromVersion != "dev" {
		t.Fatalf("pending %+v %v", st, err)
	}
	if err := Rollback(exe); err != nil {
		t.Fatal(err)
	}
	back, _ := os.ReadFile(exe)
	if string(back) != "old-binary" {
		t.Fatalf("rolled back to %q", back)
	}
}

func TestRollbackRestoresMissingExe(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe+".prev", []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Rollback(exe); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != "old" {
		t.Fatalf("exe %q %v", got, err)
	}
	if _, err := os.Stat(exe + ".prev"); !os.IsNotExist(err) {
		t.Fatalf("prev still there: %v", err)
	}
}

func TestApplyBadDownload(t *testing.T) {
	name := "tether-linux-amd64"
	good := fileOf([]byte("right"), name)
	srv := serveBody([]byte("wrong"))
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: good, Serial: 4, State: filepath.Join(dir, "update.json"),
		Run: probeSerial(4),
	})
	if WordOf(err) != "bad-download" {
		t.Fatalf("got %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "keep" {
		t.Fatalf("exe changed to %q", got)
	}
	if _, statErr := os.Stat(exe + ".new"); !os.IsNotExist(statErr) {
		t.Fatalf(".new left behind: %v", statErr)
	}
}

func TestApplyProbeSerialMismatch(t *testing.T) {
	body := []byte("bytes")
	name := "tether-linux-amd64"
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("keep"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: 4,
		State: filepath.Join(dir, "update.json"), Run: probeSerial(9),
	})
	if WordOf(err) != "probe" {
		t.Fatalf("got %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "keep" {
		t.Fatalf("exe changed to %q", got)
	}
	if _, statErr := os.Stat(exe + ".prev"); !os.IsNotExist(statErr) {
		t.Fatal("prev was written before the probe")
	}
}

func TestApplyKeepPrevLeavesRunningBinary(t *testing.T) {
	first, second := []byte("first-staged"), []byte("second-staged")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv1 := serveBody(first)
	defer srv1.Close()
	srv2 := serveBody(second)
	defer srv2.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv1.URL + "/", File: fileOf(first, name), Serial: 4,
		Version: "0.9.0", From: "dev", State: state, Run: probeSerial(4),
	}); err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv2.URL + "/", File: fileOf(second, name), Serial: 5,
		Version: "0.9.1", From: "dev", State: state, Run: probeSerial(5), KeepPrev: true,
	}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(exe)
	if err != nil || string(got) != string(second) {
		t.Fatalf("exe %q %v", got, err)
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "running" {
		t.Fatalf("prev %q %v", prev, err)
	}
	st, err := Load(state)
	if err != nil || st.Pending == nil || st.Pending.Serial != 5 {
		t.Fatalf("pending %+v %v", st, err)
	}
	if err := Rollback(exe); err != nil {
		t.Fatal(err)
	}
	back, _ := os.ReadFile(exe)
	if string(back) != "running" {
		t.Fatalf("rolled back to %q", back)
	}
}

func TestApplyKeepPrevFromPendingWithoutFlag(t *testing.T) {
	first, second := []byte("first-staged"), []byte("second-staged")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv1 := serveBody(first)
	defer srv1.Close()
	srv2 := serveBody(second)
	defer srv2.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv1.URL + "/", File: fileOf(first, name), Serial: 4,
		Version: "0.9.0", From: "dev", State: state, Run: probeSerial(4),
	}); err != nil {
		t.Fatal(err)
	}
	if err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv2.URL + "/", File: fileOf(second, name), Serial: 5,
		Version: "0.9.1", From: "dev", State: state, Run: probeSerial(5),
	}); err != nil {
		t.Fatal(err)
	}
	prev, err := os.ReadFile(exe + ".prev")
	if err != nil || string(prev) != "running" {
		t.Fatalf("prev %q %v", prev, err)
	}
}

func TestApplyRefusesSerialNotNewerThanPending(t *testing.T) {
	body := []byte("again")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("staged"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(exe+".prev", []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := SetPending(state, Pending{Serial: 5, FromVersion: "dev", At: "t"}); err != nil {
		t.Fatal(err)
	}
	for _, serial := range []int64{5, 4} {
		err := Apply(context.Background(), ApplyRequest{
			Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: serial,
			Version: "0.9.0", From: "dev", State: state, Run: probeSerial(serial), KeepPrev: true,
		})
		if WordOf(err) != "stale" {
			t.Fatalf("serial %d: %v", serial, err)
		}
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "staged" {
		t.Fatalf("exe %q", got)
	}
	prev, _ := os.ReadFile(exe + ".prev")
	if string(prev) != "running" {
		t.Fatalf("prev %q", prev)
	}
}

func TestApplyRefusesSerialNotNewerThanRunning(t *testing.T) {
	prevSerial := Serial
	t.Cleanup(func() { Serial = prevSerial })
	Serial = "9"
	body := []byte("older")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: 9,
		Version: "0.9.0", From: "dev", State: filepath.Join(dir, "update.json"), Run: probeSerial(9),
	})
	if WordOf(err) != "stale" {
		t.Fatalf("got %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "running" {
		t.Fatalf("exe %q", got)
	}
}

func TestApplyRefusesUnreadableState(t *testing.T) {
	body := []byte("new")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("running"), 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(dir, "update.json")
	if err := os.WriteFile(state, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: 4,
		Version: "0.9.0", From: "dev", State: state, Run: probeSerial(4), KeepPrev: true,
	})
	if WordOf(err) != "unreadable" {
		t.Fatalf("got %v", err)
	}
	got, _ := os.ReadFile(exe)
	if string(got) != "running" {
		t.Fatalf("exe %q", got)
	}
}

func TestApplyCodesign(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("codesign runs on macOS")
	}
	body := []byte("signed")
	name := "tether-" + runtime.GOOS + "-" + runtime.GOARCH
	srv := serveBody(body)
	defer srv.Close()
	dir := t.TempDir()
	exe := filepath.Join(dir, "tether")
	if err := os.WriteFile(exe, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	var signs int
	run := func(ctx context.Context, bin string, args []string, env []string) ([]byte, error) {
		if bin == "/usr/bin/codesign" {
			signs++
			return nil, nil
		}
		return probeSerial(3)(ctx, bin, args, env)
	}
	err := Apply(context.Background(), ApplyRequest{
		Exe: exe, Base: srv.URL + "/", File: fileOf(body, name), Serial: 3,
		State: filepath.Join(dir, "update.json"), Identity: "Test", Run: run,
	})
	if err != nil || signs != 2 {
		t.Fatalf("codesign calls %d err %v", signs, err)
	}
}
