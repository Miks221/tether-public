//go:build unix

package rpc_test

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
	"github.com/Miks221/tether-public/internal/cursor/molten/rpc/rpctest"
)

func TestPeerSocketChecks(t *testing.T) {
	cases := map[string]struct {
		break_ func(t *testing.T, d *rpctest.Daemon)
		want   error
	}{
		"socket open to group":       {func(t *testing.T, d *rpctest.Daemon) { must(t, os.Chmod(d.Sock(), 0o660)) }, rpc.ErrPeer},
		"socket open to all":         {func(t *testing.T, d *rpctest.Daemon) { must(t, os.Chmod(d.Sock(), 0o666)) }, rpc.ErrPeer},
		"directory group-readable":   {func(t *testing.T, d *rpctest.Daemon) { must(t, os.Chmod(d.Root, 0o750)) }, rpc.ErrPeer},
		"directory others may enter": {func(t *testing.T, d *rpctest.Daemon) { must(t, os.Chmod(d.Root, 0o701)) }, rpc.ErrPeer},
		"socket is a link": {func(t *testing.T, d *rpctest.Daemon) {
			real := filepath.Join(d.Root, "real.sock")
			must(t, os.Rename(d.Sock(), real))
			must(t, os.Symlink(real, d.Sock()))
		}, rpc.ErrPeer},
		"socket is a file": {func(t *testing.T, d *rpctest.Daemon) {
			must(t, os.Rename(d.Sock(), filepath.Join(d.Root, "real.sock")))
			must(t, os.WriteFile(d.Sock(), nil, 0o600))
		}, rpc.ErrPeer},
		"record is a link": {func(t *testing.T, d *rpctest.Daemon) {
			rec := filepath.Join(d.Root, d.Profile.InfoFile)
			must(t, os.Rename(rec, rec+".real"))
			must(t, os.Symlink(rec+".real", rec))
		}, rpc.ErrPeer},
		"pid file is a link": {func(t *testing.T, d *rpctest.Daemon) {
			rec := filepath.Join(d.Root, d.Profile.PIDFile)
			must(t, os.Rename(rec, rec+".real"))
			must(t, os.Symlink(rec+".real", rec))
		}, rpc.ErrPeer},
		"record too large": {func(t *testing.T, d *rpctest.Daemon) {
			in := d.Info()
			body := `{"procId":` + itoa(in.PID) + `,"startedAt":"` + in.Start.UTC().Format(time.ANSIC) + `"` +
				`,"appVersion":"` + in.Version + `","pad":"` + strings.Repeat("x", 4<<10) + `"}`
			must(t, os.WriteFile(filepath.Join(d.Root, d.Profile.InfoFile), []byte(body), 0o600))
		}, rpc.ErrPeer},
		"pid file disagrees": {func(t *testing.T, d *rpctest.Daemon) {
			d.SetInfo(func(in *rpctest.Info) { in.PIDText = itoa(in.PID+1) + "\n" })
		}, rpc.ErrPeer},
		"record unreadable": {func(t *testing.T, d *rpctest.Daemon) {
			must(t, os.WriteFile(filepath.Join(d.Root, d.Profile.InfoFile), []byte("not json"), 0o600))
		}, rpc.ErrPeer},
		"no socket": {func(t *testing.T, d *rpctest.Daemon) { d.Stop() }, rpc.ErrUnavailable},
		"no record": {func(t *testing.T, d *rpctest.Daemon) {
			must(t, os.Remove(filepath.Join(d.Root, d.Profile.InfoFile)))
		}, rpc.ErrUnavailable},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			d := rpctest.New(t, nil)
			tc.break_(t, d)
			c := newClient(t, d)
			err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil)
			if !errors.Is(err, tc.want) {
				t.Fatalf("call = %v, want %v", err, tc.want)
			}
			time.Sleep(50 * time.Millisecond) // a dial would be counted by now
			if d.Conns() != 0 {
				t.Fatalf("dialed a daemon that failed its checks (%d connections)", d.Conns())
			}
			want := map[error]string{rpc.ErrPeer: "peer", rpc.ErrUnavailable: "daemon-missing"}[tc.want]
			if r := rpc.Reason(err); r != want {
				t.Fatalf("reason %q, want %q", r, want)
			}
		})
	}

	t.Run("another user's socket", func(t *testing.T) {
		d := rpctest.New(t, nil)
		fi, err := os.Lstat(d.Sock())
		must(t, err)
		if err := rpc.CheckSocket(fi, os.Getuid()); err != nil {
			t.Fatalf("own socket refused: %v", err)
		}
		other := otherOwner{fi, uint32(os.Getuid() + 1)}
		if err := rpc.CheckSocket(other, os.Getuid()); !errors.Is(err, rpc.ErrPeer) {
			t.Fatalf("another user's socket = %v", err)
		}
		dir, err := os.Lstat(d.Root)
		must(t, err)
		if err := rpc.CheckSocketDir(otherOwner{dir, uint32(os.Getuid() + 1)}, os.Getuid()); !errors.Is(err, rpc.ErrPeer) {
			t.Fatalf("another user's directory = %v", err)
		}
	})
}

// otherOwner is a file info whose owner is someone else.
type otherOwner struct {
	fs.FileInfo
	uid uint32
}

func (o otherOwner) Sys() any {
	st := *o.FileInfo.Sys().(*syscall.Stat_t)
	st.Uid = o.uid
	return &st
}

func TestPeerPIDMismatch(t *testing.T) {
	d := rpctest.New(t, nil)
	d.SetInfo(func(in *rpctest.Info) { in.PID = os.Getppid() })
	c := newClient(t, d)
	err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil)
	if !errors.Is(err, rpc.ErrPeer) {
		t.Fatalf("call = %v, want ErrPeer", err)
	}
	for deadline := time.Now().Add(2 * time.Second); d.Conns() == 0 && time.Now().Before(deadline); {
		time.Sleep(5 * time.Millisecond)
	}
	if d.Conns() != 1 {
		t.Fatalf("connections = %d, want the one that was checked and closed", d.Conns())
	}
	if n := len(d.Calls()); n != 0 {
		t.Fatalf("%d requests sent to the wrong process", n)
	}
}

func TestPeerStartTimeMismatch(t *testing.T) {
	actual, err := rpc.ProcessStart(os.Getpid())
	must(t, err)
	// The fake writes the start cut to the second, as the daemon does, so
	// each written time is up to a second before the one set here.
	tol := rpc.StartTolerance
	cases := []struct {
		name  string
		start time.Time
		ok    bool
	}{
		{"record well before the process start", actual.Add(-tol - 2*time.Second), false},
		{"record well after the process start", actual.Add(tol + 2*time.Second), false},
		{"record a little before", actual.Add(-tol + time.Second), true},
		{"record a little after", actual.Add(tol - time.Second), true},
		{"record at the process start", actual, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := rpctest.New(t, nil)
			d.SetInfo(func(in *rpctest.Info) { in.Start = tc.start })
			c := newClient(t, d)
			err := c.Call(context.Background(), rpc.ListSessions(), struct{}{}, nil)
			if tc.ok && err != nil {
				t.Fatalf("call = %v", err)
			}
			if !tc.ok {
				if !errors.Is(err, rpc.ErrPeer) {
					t.Fatalf("call = %v, want ErrPeer", err)
				}
				if n := len(d.Calls()); n != 0 {
					t.Fatalf("%d requests sent", n)
				}
			}
		})
	}
}

func TestEndpointSocketGone(t *testing.T) {
	d := rpctest.New(t, nil)
	c := newClient(t, d)
	if err := c.Endpoint(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.Stop()
	_ = os.Remove(d.Sock())
	if err := c.Endpoint(context.Background()); !errors.Is(err, rpc.ErrUnavailable) {
		t.Fatalf("%v", err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
