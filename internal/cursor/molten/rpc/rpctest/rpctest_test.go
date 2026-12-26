package rpctest

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/molten/rpc"
)

// rawClient speaks h2c to the fake daemon without the rpc client, so the
// fake is checked on its own.
func rawClient(t *testing.T, d *Daemon) *http.ClientConn {
	t.Helper()
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialFake(ctx, d) },
	}
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	cc, err := tr.NewClientConn(context.Background(), "http", "fake:80")
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { cc.Close() })
	return cc
}

func post(t *testing.T, cc *http.ClientConn, d *Daemon, m rpc.Method, ct string, body []byte) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "http://fake/"+d.Profile.Service+"/"+d.Profile.Methods[m], bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Connect-Protocol-Version", "1")
	return cc.RoundTrip(req)
}

func TestFakeUnary(t *testing.T) {
	d := New(t, nil)
	d.On(rpc.ListSessions(), func(c Call) Reply { return Reply{Body: map[string]any{"n": 2}} })
	cc := rawClient(t, d)
	resp, err := post(t, cc, d, rpc.ListSessions(), "application/json", []byte(`{"all":true}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || string(raw) != `{"n":2}` {
		t.Fatalf("answer %d %s", resp.StatusCode, raw)
	}
	calls := d.CallsTo(rpc.ListSessions())
	if len(calls) != 1 || string(calls[0].Body) != `{"all":true}` || calls[0].ContentType != "application/json" || calls[0].Protocol != "1" {
		t.Fatalf("recorded %+v", calls)
	}
	resp, err = post(t, cc, d, rpc.GetDaemonInfo(), "application/json", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	var hello map[string]any
	json.NewDecoder(resp.Body).Decode(&hello)
	resp.Body.Close()
	if hello["revision"] != "7" || int(hello["procId"].(float64)) != d.Info().PID {
		t.Fatalf("default hello %v", hello)
	}
	d.On(rpc.SendMessage(), func(Call) Reply { return Reply{Code: "failed_precondition"} })
	resp, err = post(t, cc, d, rpc.SendMessage(), "application/json", []byte(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("error status %d", resp.StatusCode)
	}
}

func TestFakeStreamSnapshot(t *testing.T) {
	d := New(t, nil)
	d.On(rpc.WatchSessionInteractions(), func(Call) Reply {
		return Reply{Frames: []any{map[string]any{"snapshot": map[string]any{}}, map[string]any{"state": 1}}}
	})
	cc := rawClient(t, d)
	resp, err := post(t, cc, d, rpc.WatchSessionInteractions(), "application/connect+json", Envelope(0, []byte(`{"sid":"a"}`)))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var hdr [5]byte
	if _, err := io.ReadFull(resp.Body, hdr[:]); err != nil {
		t.Fatal(err)
	}
	msg := make([]byte, binary.BigEndian.Uint32(hdr[1:]))
	io.ReadFull(resp.Body, msg)
	if hdr[0] != 0 || string(msg) != `{"snapshot":{}}` {
		t.Fatalf("first frame %v %s", hdr, msg)
	}
	if c := d.CallsTo(rpc.WatchSessionInteractions()); len(c) != 1 || string(c[0].Body) != `{"sid":"a"}` {
		t.Fatalf("stream request recorded as %+v", c)
	}
}

func TestFakeDropAndRestart(t *testing.T) {
	d := New(t, nil)
	d.On(rpc.ListSessions(), func(Call) Reply { return Reply{Drop: true} })
	cc := rawClient(t, d)
	if resp, err := post(t, cc, d, rpc.ListSessions(), "application/json", []byte(`{}`)); err == nil {
		resp.Body.Close()
		t.Fatal("dropped call answered")
	}
	d.On(rpc.ListSessions(), nil)
	d.Restart()
	cc = rawClient(t, d)
	resp, err := post(t, cc, d, rpc.ListSessions(), "application/json", []byte(`{}`))
	if err != nil {
		t.Fatalf("after restart: %v", err)
	}
	resp.Body.Close()
	if d.Conns() != 2 {
		t.Fatalf("conns = %d, want 2", d.Conns())
	}
}

func TestFakeRecordsNameThisProcess(t *testing.T) {
	d := New(t, nil)
	in := d.Info()
	start, err := rpc.ProcessStart(in.PID)
	if err != nil {
		t.Fatal(err)
	}
	if in.Start.After(start) || start.Sub(in.Start) >= time.Second || in.Start.Nanosecond() != 0 {
		t.Fatalf("record start %v vs process start %v, want it cut to the second", in.Start, start)
	}
}

// The records are written the way the daemon writes them: a whole-second
// UTC time with an unpadded day, and the pid file as the pid and that time.
func TestFakeRecordFormat(t *testing.T) {
	d := New(t, nil)
	in := d.Info()
	raw, err := os.ReadFile(filepath.Join(d.Root, d.Profile.InfoFile))
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	want := in.Start.UTC().Format("Mon Jan 2 15:04:05 2006")
	if rec[d.Profile.Info.Start] != want {
		t.Fatalf("record start %v, want %q", rec[d.Profile.Info.Start], want)
	}
	pid, err := os.ReadFile(filepath.Join(d.Root, d.Profile.PIDFile))
	if err != nil {
		t.Fatal(err)
	}
	if string(pid) != strconv.Itoa(in.PID)+" "+want {
		t.Fatalf("pid file %q", pid)
	}
}
