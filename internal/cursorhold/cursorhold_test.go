package cursorhold

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNewValidates(t *testing.T) {
	now := time.Date(2026, 11, 26, 3, 30, 0, 0, time.UTC)
	h, err := New(now, DefaultFor, "")
	if err != nil || h.Reason != DefaultReason || !h.Until.Equal(now.Add(45*time.Minute)) {
		t.Fatalf("default: %+v %v", h, err)
	}
	if !h.Active(now.Add(44*time.Minute)) || h.Active(now.Add(45*time.Minute)) || (Hold{}).Active(now) {
		t.Fatal("Active")
	}
	for _, c := range []struct {
		d      time.Duration
		reason string
	}{{59 * time.Second, "x"}, {MaxFor + time.Second, "x"}, {time.Hour, "DB"}, {time.Hour, "a b"}, {time.Hour, strings.Repeat("a", 33)}, {time.Hour, "-x"}} {
		if _, err := New(now, c.d, c.reason); err == nil {
			t.Fatalf("accepted %v %q", c.d, c.reason)
		}
	}
}

func TestReadWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cursor-hold.json")
	if _, ok, err := Read(path); ok || err != nil {
		t.Fatalf("missing: %v %v", ok, err)
	}
	h, _ := New(time.Now(), time.Hour, "db-maintenance")
	if err := Write(path, h); err != nil {
		t.Fatal(err)
	}
	got, ok, err := Read(path)
	if err != nil || !ok || !got.Until.Equal(h.Until) || got.Reason != h.Reason {
		t.Fatalf("read back: %+v %v %v", got, ok, err)
	}
	if fi, _ := os.Stat(path); os.PathSeparator == '/' && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	long := `{"since":"2026-11-26T03:30:00Z","until":"2026-12-26T03:30:00Z","reason":"x"}`
	if err := os.WriteFile(path, []byte(long), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, _ := Read(path); got.Until.Sub(got.Since) != MaxFor {
		t.Fatalf("a month-long hold is not cut: %+v", got)
	}
	for _, bad := range []string{`{}`, `nope`, `{"since":"2026-11-26T03:30:00Z","until":"2026-11-26T04:30:00Z","reason":"A B"}`, strings.Repeat(" ", 5000)} {
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := Read(path); ok || err == nil {
			t.Fatalf("%.20q read as a hold", bad)
		}
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err != nil {
		t.Fatalf("second remove: %v", err)
	}
}
