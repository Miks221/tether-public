package relaysetup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const cloudflaredPath = "/opt/tether/tools/cloudflared"

func releaseFetch(ctx context.Context, address string) (io.ReadCloser, error) {
	client := &http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(request *http.Request, previous []*http.Request) error {
		if len(previous) >= 5 || !trustedReleaseURL(request.URL) {
			return fmt.Errorf("untrusted release redirect")
		}
		return nil
	}}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil || !trustedReleaseURL(request.URL) {
		return nil, fmt.Errorf("invalid release URL")
	}
	request.Header.Set("User-Agent", "tether-setup")
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("cannot download the official cloudflared release")
	}
	if response.StatusCode != http.StatusOK {
		response.Body.Close()
		return nil, fmt.Errorf("cloudflared download returned HTTP %d", response.StatusCode)
	}
	return response.Body, nil
}

func trustedReleaseURL(address *url.URL) bool {
	if address == nil || address.Scheme != "https" || address.User != nil || address.Port() != "" {
		return false
	}
	switch address.Hostname() {
	case "api.github.com", "github.com", "release-assets.githubusercontent.com", "objects.githubusercontent.com":
		return true
	}
	return false
}

func (j *job) ensureCloudflared() (string, error) {
	if binary, err := j.opt.LookPath("cloudflared"); err == nil {
		return binary, nil
	}
	destination := j.disk(cloudflaredPath)
	if info, err := os.Lstat(destination); err == nil {
		if !info.Mode().IsRegular() || info.Mode().Perm()&0o022 != 0 || info.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("cloudflared installation has unsafe permissions or file type")
		}
		return destination, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if !j.opt.InstallCloudflared {
		return "", errNeedCloudflared
	}
	arch := j.opt.Arch
	if arch == "" {
		arch = runtime.GOARCH
	}
	if arch != "amd64" && arch != "arm64" {
		return "", fmt.Errorf("automatic cloudflared installation supports Linux amd64 and arm64")
	}
	fetch := j.opt.Fetch
	if fetch == nil {
		fetch = releaseFetch
	}
	body, err := fetch(j.ctx, "https://api.github.com/repos/cloudflare/cloudflared/releases/latest")
	if err != nil {
		return "", err
	}
	var release struct {
		Tag    string `json:"tag_name"`
		Assets []struct {
			Name   string `json:"name"`
			URL    string `json:"browser_download_url"`
			Digest string `json:"digest"`
			Size   int64  `json:"size"`
		} `json:"assets"`
	}
	err = json.NewDecoder(io.LimitReader(body, 2<<20)).Decode(&release)
	body.Close()
	if err != nil || safeVersion(release.Tag) != nil {
		return "", fmt.Errorf("invalid cloudflared release manifest")
	}
	name := "cloudflared-linux-" + arch
	for _, asset := range release.Assets {
		if asset.Name != name {
			continue
		}
		expectedURL := "https://github.com/cloudflare/cloudflared/releases/download/" + release.Tag + "/" + name
		digest, digestErr := hex.DecodeString(strings.TrimPrefix(asset.Digest, "sha256:"))
		if asset.URL != expectedURL || !strings.HasPrefix(asset.Digest, "sha256:") || digestErr != nil || len(digest) != sha256.Size || asset.Size < 1 || asset.Size > 128<<20 {
			return "", fmt.Errorf("cloudflared release has no valid download checksum")
		}
		fmt.Fprintf(j.opt.Stdout, "cloudflared: installing official release %s (%s), checking size and SHA-256\n", release.Tag, arch)
		binary, err := fetch(j.ctx, asset.URL)
		if err != nil {
			return "", err
		}
		defer binary.Close()
		if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
			return "", err
		}
		file, err := os.CreateTemp(filepath.Dir(destination), ".cloudflared-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(file.Name())
		hash := sha256.New()
		written, copyErr := io.Copy(io.MultiWriter(file, hash), io.LimitReader(binary, asset.Size+1))
		syncErr := file.Sync()
		closeErr := file.Close()
		if copyErr != nil || syncErr != nil || closeErr != nil || written != asset.Size || hex.EncodeToString(hash.Sum(nil)) != hex.EncodeToString(digest) {
			return "", fmt.Errorf("cloudflared download failed its size or SHA-256 check; nothing was installed")
		}
		if err := os.Chmod(file.Name(), 0o755); err != nil {
			return "", err
		}
		if err := os.Rename(file.Name(), destination); err != nil {
			return "", err
		}
		return destination, nil
	}
	return "", fmt.Errorf("cloudflared release has no build for %s", arch)
}
