package rpc_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	spec "github.com/Miks221/tether-public/internal/cursor/adapters/v3_32_24/molten"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func writeRecords(t *testing.T, p rpc.Profile, info, pid string) string {
	t.Helper()
	root := t.TempDir()
	must(t, os.WriteFile(filepath.Join(root, p.InfoFile), []byte(info), 0o600))
	must(t, os.WriteFile(filepath.Join(root, p.PIDFile), []byte(pid), 0o600))
	return root
}

func infoJSON(start string) string {
	return `{"procId":57940,"startedAt":` + start + `,"built":true,"appVersion":"` + rpctest.Version + `","commit":"0000000","buildDate":"x"}`
}

// The daemon writes its start as a whole-second UTC time in the form
// "Thu Dec 3 04:33:56 2026", and the pid file as the pid, a space and the
// same time.
func TestRecordFormat(t *testing.T) {
	p := rpctest.Profile()
	dec3 := time.Date(2026, 12, 3, 4, 33, 56, 0, time.UTC)
	dec13 := time.Date(2026, 12, 13, 4, 33, 56, 0, time.UTC)
	ok := []struct {
		name, start, pid string
		want             time.Time
	}{
		{"one-digit day", `"Thu Dec 3 04:33:56 2026"`, "57940 Thu Dec 3 04:33:56 2026", dec3},
		{"one-digit day, padded", `"Thu Dec  3 04:33:56 2026"`, "57940 Thu Dec  3 04:33:56 2026", dec3},
		{"two-digit day", `"Sun Dec 13 04:33:56 2026"`, "57940 Sun Dec 13 04:33:56 2026", dec13},
		{"pid file ends in a newline", `"Thu Dec 3 04:33:56 2026"`, "57940 Thu Dec 3 04:33:56 2026\n", dec3},
		{"padding differs between the files", `"Thu Dec 3 04:33:56 2026"`, "57940 Thu Dec  3 04:33:56 2026", dec3},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRecords(t, p, infoJSON(tc.start), tc.pid)
			pid, start, version, err := rpc.ReadRecord(root, p)
			if err != nil {
				t.Fatalf("ReadRecord = %v", err)
			}
			if pid != 57940 || !start.Equal(tc.want) || start.Location() != time.UTC || version != rpctest.Version {
				t.Fatalf("record %d %v %q", pid, start, version)
			}
		})
	}

	bad := []struct{ name, start, pid string }{
		{"epoch milliseconds", `1796272436000`, "57940 Thu Dec 3 04:33:56 2026"},
		{"epoch milliseconds as text", `"1796272436000"`, "57940 Thu Dec 3 04:33:56 2026"},
		{"RFC 3339", `"2026-12-03T04:33:56Z"`, "57940 Thu Dec 3 04:33:56 2026"},
		{"fractional seconds", `"Thu Dec 3 04:33:56.521 2026"`, "57940 Thu Dec 3 04:33:56.521 2026"},
		{"zone named", `"Thu Dec 3 04:33:56 UTC 2026"`, "57940 Thu Dec 3 04:33:56 UTC 2026"},
		{"wrong weekday", `"Fri Dec 3 04:33:56 2026"`, "57940 Fri Dec 3 04:33:56 2026"},
		{"zero-padded day", `"Thu Dec 03 04:33:56 2026"`, "57940 Thu Dec 03 04:33:56 2026"},
		{"empty start", `""`, "57940 Thu Dec 3 04:33:56 2026"},
		{"pid file without the time", `"Thu Dec 3 04:33:56 2026"`, "57940"},
		{"pid file with another pid", `"Thu Dec 3 04:33:56 2026"`, "57941 Thu Dec 3 04:33:56 2026"},
		{"pid file with another time", `"Thu Dec 3 04:33:56 2026"`, "57940 Thu Dec 3 04:33:57 2026"},
		{"pid file with a sign", `"Thu Dec 3 04:33:56 2026"`, "+57940 Thu Dec 3 04:33:56 2026"},
		{"pid file with two spaces", `"Thu Dec 3 04:33:56 2026"`, "57940  Thu Dec 3 04:33:56 2026"},
		{"pid file with trailing words", `"Thu Dec 3 04:33:56 2026"`, "57940 Thu Dec 3 04:33:56 2026 x"},
	}
	for _, tc := range bad {
		t.Run(tc.name, func(t *testing.T) {
			root := writeRecords(t, p, infoJSON(tc.start), tc.pid)
			if _, _, _, err := rpc.ReadRecord(root, p); !errors.Is(err, rpc.ErrPeer) {
				t.Fatalf("ReadRecord = %v, want ErrPeer", err)
			}
		})
	}
}

// The record's start is cut to the second, so it is up to a second before
// the process's; it passes when the two are at most 5 seconds apart either
// way.
func TestStartTolerance(t *testing.T) {
	if rpc.StartTolerance != 5*time.Second {
		t.Fatalf("start tolerance %v, want 5s", rpc.StartTolerance)
	}
	actual := time.Date(2026, 12, 3, 4, 33, 56, 521069000, time.UTC)
	for _, tc := range []struct {
		name     string
		recorded time.Time
		ok       bool
	}{
		{"cut to the second", actual.Truncate(time.Second), true},
		{"same instant", actual, true},
		{"5s before", actual.Add(-5 * time.Second), true},
		{"5s after", actual.Add(5 * time.Second), true},
		{"just over 5s before", actual.Add(-5*time.Second - time.Nanosecond), false},
		{"just over 5s after", actual.Add(5*time.Second + time.Nanosecond), false},
		{"a minute after", actual.Add(time.Minute), false},
		{"a minute before", actual.Add(-time.Minute), false},
	} {
		err := rpc.CheckStart(actual, tc.recorded)
		if tc.ok && err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		if !tc.ok && !errors.Is(err, rpc.ErrPeer) {
			t.Errorf("%s: %v, want ErrPeer", tc.name, err)
		}
	}
}

// Cursor 3.32.25 writes daemon.json startTime as an unpadded whole-second
// UTC string, and molten-daemon.pid as "<pid> <the same time>" with no
// trailing newline.
func TestDaemonRecordTime(t *testing.T) {
	if rpc.StartTolerance != 5*time.Second {
		t.Fatalf("start tolerance %v, want 5s", rpc.StartTolerance)
	}
	p := spec.Spec().Profile
	const start = "Thu Dec 3 04:33:56 2026"
	want := time.Date(2026, 12, 3, 4, 33, 56, 0, time.UTC)
	if start != want.Format("Mon Jan 2 15:04:05 2006") {
		t.Fatalf("sample %q is not the unpadded layout", start)
	}
	info := `{"` + p.Info.PID + `":57940,"` + p.Info.Start + `":"` + start + `","` + p.Info.Version + `":"3.32.25"}`
	pidText := "57940 " + start
	if strings.Contains(pidText, "\n") || strings.Contains(start, "Dec 03") {
		t.Fatalf("sample is padded or has a newline: %q", pidText)
	}
	root := writeRecords(t, p, info, pidText)
	pid, got, version, err := rpc.ReadRecord(root, p)
	if err != nil {
		t.Fatalf("ReadRecord = %v", err)
	}
	if pid != 57940 || !got.Equal(want) || got.Location() != time.UTC || version != "3.32.25" {
		t.Fatalf("record %d %v %q", pid, got, version)
	}
}
