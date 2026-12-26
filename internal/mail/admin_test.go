package mail

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/unixsock"
)

func adminRig(t *testing.T, uid ...int) (*rig, *Admin, string) {
	t.Helper()
	if runtime.GOOS != "linux" && runtime.GOOS != "darwin" {
		t.Skip("the mailbox serves on Linux and macOS")
	}
	r := cloudSeat(t)
	dir, err := os.MkdirTemp("", "ma")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "admin.sock")
	ln, err := unixsock.Listen(sock, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	a := NewAdmin(r.s, nil)
	if len(uid) > 0 {
		a.uid = uid[0] // as if the mailbox ran as that user
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go a.Serve(ctx, ln)
	return r, a, sock
}

func TestAdminAddStoresHashOnly(t *testing.T) {
	r, _, sock := adminRig(t)
	ctx := context.Background()
	key, _ := NewKey(KeyPrefix)
	var out map[string]string
	if err := AdminCall(ctx, sock, "add", AddInput{Name: "uat", Kind: KindCloud, Intro: "测试", KeySHA256: KeyHash(key)}, &out); err != nil {
		t.Fatal(err)
	}
	var list struct {
		Participants []Participant `json:"participants"`
	}
	if err := AdminCall(ctx, sock, "list", nil, &list); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range list.Participants {
		found = found || p.Name == "uat"
	}
	if !found {
		t.Fatalf("list: %+v", list)
	}
	raw, _ := os.ReadFile(r.store.Path)
	wal, _ := os.ReadFile(r.store.Path + "-wal")
	if strings.Contains(string(raw)+string(wal), key) || !strings.Contains(string(raw)+string(wal), KeyHash(key)) {
		t.Fatal("the database must hold the key's hash and never the key")
	}
	// errors come back as text, the roster unchanged
	if err := AdminCall(ctx, sock, "add", AddInput{Name: "uat", Kind: KindCloud, KeySHA256: KeyHash(key)}, nil); err == nil {
		t.Fatal("added twice")
	}
	if err := AdminCall(ctx, sock, "nonsense", nil, nil); err == nil {
		t.Fatal("an unknown command")
	}
	var st Status
	if err := AdminCall(ctx, sock, "status", nil, &st); err != nil || st.Participants != 7 {
		t.Fatalf("status: %+v %v", st, err)
	}
}

func TestAdminRefusesOtherUID(t *testing.T) {
	r, _, sock := adminRig(t, os.Getuid()+1)
	key, _ := NewKey(KeyPrefix)
	err := AdminCall(context.Background(), sock, "add", AddInput{Name: "intruder", Kind: KindCloud, KeySHA256: KeyHash(key)}, nil)
	if err == nil {
		t.Fatal("a connection from another user was served")
	}
	ps, _ := r.s.List()
	for _, p := range ps {
		if p.Name == "intruder" {
			t.Fatal("the roster changed")
		}
	}
}

func TestAdminCallWithoutServer(t *testing.T) {
	err := AdminCall(context.Background(), filepath.Join(t.TempDir(), "none.sock"), "list", nil, nil)
	if err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("no server: %v", err)
	}
}
