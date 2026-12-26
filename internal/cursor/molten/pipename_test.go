package molten

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// pipeVector is one case of testdata/pipename.json, computed offline by
// running Cursor 3.32.25's own root and endpoint functions (engine.cjs)
// under Node's path.win32 / path.posix.
type pipeVector struct {
	GOOS           string  `json:"goos"`
	Home           string  `json:"home"`
	DataFolderName *string `json:"data_folder_name"`
	User           string  `json:"user"`
	Prefix         string  `json:"prefix"`
	HashLen        int     `json:"hash_len"`
	Root           string  `json:"root"`
	Address        string  `json:"address"`
}

// vectorLayout carries the names the vectors were computed with.
func vectorLayout(v pipeVector) RootLayout {
	return RootLayout{
		Base:              []string{".grok", "agent-host-daemon"},
		DefaultDataFolder: ".cursor",
		Accept:            []RootPrefix{{Parent: ".grok", Prefix: "agent-host-daemon"}},
		Backends:          "backends",
		Socket:            "daemon.sock",
		PipePrefix:        v.Prefix,
		PipeHashLen:       v.HashLen,
	}
}

func TestPipeName(t *testing.T) {
	raw, err := os.ReadFile("testdata/pipename.json")
	if err != nil {
		t.Fatal(err)
	}
	var vectors []pipeVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatal(err)
	}
	if len(vectors) < 100 {
		t.Fatalf("only %d vectors", len(vectors))
	}
	windows := 0
	for i, v := range vectors {
		l := vectorLayout(v)
		dfn := ""
		if v.DataFolderName != nil {
			dfn = *v.DataFolderName
		}
		root := DefaultRoot(v.GOOS, v.Home, l, dfn)
		if root != v.Root {
			t.Errorf("#%d %s home %q folder %q: root %q, want %q", i, v.GOOS, v.Home, dfn, root, v.Root)
			continue
		}
		if got := l.Address(v.GOOS, root, v.User); got != v.Address {
			t.Errorf("#%d %s root %q user %q: address %q, want %q", i, v.GOOS, root, v.User, got, v.Address)
		}
		if v.GOOS == "windows" {
			windows++
			if got := PipeName(v.Prefix, v.User, v.Root, v.HashLen); got != v.Address {
				t.Errorf("#%d PipeName %q, want %q", i, got, v.Address)
			}
		}
	}
	if windows < 90 {
		t.Fatalf("only %d Windows vectors", windows)
	}
}

func TestPipeNameSanitizing(t *testing.T) {
	// JavaScript replaces per UTF-16 code unit: a character outside the BMP
	// becomes two underscores.
	if got := jsSanitize("a😀b 张-._"); got != "a__b__-._" {
		t.Fatalf("sanitize: %q", got)
	}
	if got := jsSanitize("\xff"); got != "_" {
		t.Fatalf("invalid UTF-8: %q", got)
	}
	if got := PipeName("p", "", `C:\x`, 12); !strings.HasPrefix(got, `\\.\pipe\p-user-`) || len(got) != len(`\\.\pipe\p-user-`)+12 {
		t.Fatalf("empty user: %q", got)
	}
	if got := jsLower("İSTANBUL ΟΔΥΣΣΕΑΣ ΣΑ"); got != "i̇stanbul οδυσσεας σα" {
		t.Fatalf("lower: %q", got)
	}
}

func TestPipeUserNameStripsDomain(t *testing.T) {
	for in, want := range map[string]string{`DOMAIN\bob`: "bob", "bob": "bob", `a\b\c`: "c", "": ""} {
		if got := stripDomain(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}
