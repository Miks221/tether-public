package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCloudflaredDownload(tester *testing.T) {
	for _, failure := range []string{"", "digest", "size", "url", "arch"} {
		tester.Run("case-"+failure, func(tester *testing.T) {
			root := tester.TempDir()
			payload := "synthetic-cloudflared"
			digest := sha256.Sum256([]byte(payload))
			checksum := hex.EncodeToString(digest[:])
			size := len(payload)
			address := "https://github.com/cloudflare/cloudflared/releases/download/2026.1.1/cloudflared-linux-arm64"
			arch := "arm64"
			switch failure {
			case "digest":
				checksum = strings.Repeat("0", 64)
			case "size":
				size++
			case "url":
				address = "https://example.com/tool"
			case "arch":
				arch = "mips"
			}
			manifest := fmt.Sprintf(`{"tag_name":"2026.1.1","assets":[{"name":"cloudflared-linux-arm64","digest":"sha256:%s","size":%d,"browser_download_url":%q}]}`, checksum, size, address)
			downloads := 0
			job := job{ctx: context.Background(), opt: Options{Root: root, Arch: arch, InstallCloudflared: true, Stdout: io.Discard,
				LookPath: func(string) (string, error) { return "", os.ErrNotExist },
				Fetch: func(_ context.Context, url string) (io.ReadCloser, error) {
					downloads++
					if url == "https://api.github.com/repos/cloudflare/cloudflared/releases/latest" {
						return io.NopCloser(strings.NewReader(manifest)), nil
					}
					if url != address {
						tester.Fatalf("unexpected download %s", url)
					}
					return io.NopCloser(strings.NewReader(payload)), nil
				}}}
			path, err := job.ensureCloudflared()
			if failure != "" {
				if err == nil {
					tester.Fatal("invalid download installed")
				}
				if _, statErr := os.Stat(job.disk(cloudflaredPath)); !os.IsNotExist(statErr) {
					tester.Fatalf("unexpected installed file: %v", statErr)
				}
				return
			}
			if err != nil || downloads != 2 {
				tester.Fatalf("download %s error %v count %d", path, err, downloads)
			}
			body, err := os.ReadFile(path)
			if err != nil || string(body) != payload {
				tester.Fatal("incorrect binary")
			}
			info, err := os.Stat(path)
			if err != nil || info.Mode().Perm() != 0o755 {
				tester.Fatal("incorrect permissions")
			}
			if _, err := job.ensureCloudflared(); err != nil || downloads != 2 {
				tester.Fatal("rerun downloaded again")
			}
			leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".cloudflared-*"))
			if len(leftovers) != 0 {
				tester.Fatal("download temp files remain")
			}
		})
	}
}
