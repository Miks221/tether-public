package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/protocol"
)

func TestDirectoriesOnlyReturnFolders(t *testing.T) {
	n, logs := newTestNode(t)
	root := t.TempDir()
	for _, name := range []string{"b", "a"} {
		if err := os.Mkdir(filepath.Join(root, name), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "private.txt"), []byte("synthetic-private-canary"), 0600); err != nil {
		t.Fatal(err)
	}
	res, err := call(t, n, "fs.directories", `{"path":`+jsonString(root)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(directoryResult)
	if len(got.Directories) != 2 || got.Directories[0].Name != "a" || got.Directories[1].Name != "b" || got.Parent == nil {
		t.Fatalf("folders: %+v", got)
	}
	raw, _ := json.Marshal(got)
	if strings.Contains(string(raw), "private.txt") || strings.Contains(string(raw), "synthetic-private-canary") || strings.Contains(logs.String(), root) {
		t.Fatal("file data or directory path escaped")
	}
	for _, bad := range []string{"relative", `\\server\share`, `//server/share`, `\\?\C:\`, "file:///tmp", root + "\n", filepath.Join(root, "private.txt")} {
		if _, err := call(t, n, "fs.directories", `{"path":`+jsonString(bad)+`}`); code(err) != protocol.CodeBadRequest {
			t.Fatalf("bad path accepted: %q %v", bad, err)
		}
	}
}

func TestDirectoriesBoundResultsAndCancellation(t *testing.T) {
	n, _ := newTestNode(t)
	root := t.TempDir()
	for i := 0; i < 270; i++ {
		if err := os.Mkdir(filepath.Join(root, fmt.Sprintf("folder-%03d", i)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	res, err := call(t, n, "fs.directories", `{"path":`+jsonString(root)+`}`)
	if err != nil {
		t.Fatal(err)
	}
	got := res.(directoryResult)
	if !got.Truncated || len(got.Directories) != 256 {
		t.Fatalf("unbounded result: %d %v", len(got.Directories), got.Truncated)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := n.Do(ctx, Caller{}, "fs.directories", json.RawMessage(`{"path":`+jsonString(root)+`}`)); code(err) != protocol.CodeUnavailable {
		t.Fatalf("canceled: %v", err)
	}
}

func TestDirectoriesResolveLocalLinks(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "target")
	if err := os.Mkdir(target, 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Skip("creating symlinks is unavailable")
	}
	got, err := localDirectory(link, 0)
	want, wantErr := localDirectory(target, 0)
	if err != nil || wantErr != nil || got != want {
		t.Fatalf("local link: %s %v", got, err)
	}
	network := filepath.Join(root, "network")
	// Windows os.Symlink probes its target to determine the link type.
	// Direct UNC syntax rejection above remains covered without network IO.
	if runtime.GOOS != "windows" {
		if err := os.Symlink(`//example.invalid/share`, network); err == nil {
			if _, err := localDirectory(network, 0); err == nil {
				t.Fatal("network link accepted")
			}
		}
	}
	loop := filepath.Join(root, "loop")
	if err := os.Symlink(loop, loop); err == nil {
		if _, err := localDirectory(loop, 0); err == nil {
			t.Fatal("link cycle accepted")
		}
	}
}

func TestDirectoriesRequireAnExplicitGrant(t *testing.T) {
	if capability.DefaultSet()[capability.FSDirectories] {
		t.Fatal("directory browsing must be opt-in")
	}
	n, _, srv := startRemote(t, func(c *config.Node) {})
	defaultAccount(t, n)
	id := pairDevice(t, n, srv)
	client := dialRemote(t, srv)
	root := t.TempDir()
	args := `{"path":` + jsonString(root) + `}`
	refused(t, client.do(signed(n, id, "fs.directories", args)))
	if _, err := n.rem.roster.SetGrants(id.ID(), []capability.Action{capability.FSDirectories}, nil); err != nil {
		t.Fatal(err)
	}
	response := client.do(signed(n, id, "fs.directories", args))
	if response.Error != nil {
		t.Fatalf("granted request refused: %+v", response)
	}
	if _, err := n.rem.roster.SetGrants(id.ID(), nil, []capability.Action{capability.FSDirectories}); err != nil {
		t.Fatal(err)
	}
	refused(t, client.do(signed(n, id, "fs.directories", args)))
}
