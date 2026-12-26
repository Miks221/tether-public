package update

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	manifestLimit = 64 << 10
	sigLimit      = 1 << 10
	fetchTimeout  = 30 * time.Second
)

// Outcome is one accepted manifest, or the best hint from a failed round.
// Host is the host name of the source (no path, no query). Highest is the
// largest valid serial seen, including a manifest that had no file for
// this platform, so an older one cannot be accepted later.
type Outcome struct {
	Manifest Manifest
	File     File
	Base     string
	Host     string
	Highest  int64
	OK       bool
}

// Check verifies every base (mirrors and the origin). It keeps the
// highest-serial signed manifest that has a file for platform and is at
// least highest. A base that fails is skipped. When none succeeds, the
// error word is stale if any valid manifest was below highest, else
// no-build-for-platform, else bad-signature, else network.
func Check(ctx context.Context, bases []string, platform string, highest int64, keys []ed25519.PublicKey, client *http.Client) (Outcome, error) {
	client = prepare(client)
	out := Outcome{Highest: highest}
	var best Manifest
	var bestFile File
	var bestBase, bestHost string
	have := false
	sawStale, sawNoBuild, sawBad := false, false, false
	for _, base := range bases {
		if err := ValidBase(base); err != nil {
			continue
		}
		word, m, host := fetchOne(ctx, client, base, keys, highest, &out.Highest)
		switch word {
		case "":
			f, err := m.ForPlatform(platform)
			if err != nil {
				sawNoBuild = true
				continue
			}
			if !have || m.Serial > best.Serial {
				best, bestFile, bestBase, bestHost = m, f, base, host
				have = true
			}
		case "stale":
			sawStale = true
			if out.Host == "" {
				out.Host = host
			}
		case "bad-signature":
			sawBad = true
		default:
			if out.Host == "" {
				out.Host = host
			}
		}
	}
	if have {
		out.Manifest, out.File, out.Base, out.Host, out.OK = best, bestFile, bestBase, bestHost, true
		return out, nil
	}
	switch {
	case sawStale:
		return out, errStale
	case sawNoBuild:
		return out, errNoBuild
	case sawBad:
		return out, errBadSig
	default:
		return out, errNetwork
	}
}

// fetchOne reads one source. word is "" when the manifest is signed and
// not below floor. highest is raised for every valid serial, including
// one this platform cannot install. floor is the caller's stored
// highest_serial and does not move as higher serials are seen.
func fetchOne(ctx context.Context, client *http.Client, base string, keys []ed25519.PublicKey, floor int64, highest *int64) (word string, m Manifest, host string) {
	host = hostOf(base)
	raw, err := getLimited(ctx, client, base+"manifest.json", manifestLimit)
	if err != nil {
		return "network", Manifest{}, host
	}
	sig, err := getLimited(ctx, client, base+"manifest.json.sig", sigLimit)
	if err != nil {
		return "network", Manifest{}, host
	}
	m, err = Verify(raw, sig, keys)
	if err != nil {
		return "bad-signature", Manifest{}, host
	}
	if m.Serial > *highest {
		*highest = m.Serial
	}
	if m.Serial < floor {
		return "stale", m, host
	}
	return "", m, host
}

func getLimited(ctx context.Context, client *http.Client, raw string, limit int64) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || !AllowedURL(u) {
		return nil, errNetwork
	}
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, errNetwork
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errNetwork
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, errNetwork
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(body)) > limit {
		return nil, errNetwork
	}
	return body, nil
}

func prepare(c *http.Client) *http.Client {
	if c == nil {
		c = &http.Client{}
	}
	if c.CheckRedirect == nil {
		c.CheckRedirect = refuseOffHTTPS
	}
	return c
}

func refuseOffHTTPS(req *http.Request, via []*http.Request) error {
	if len(via) >= 3 || !AllowedURL(req.URL) {
		return errNetwork
	}
	return nil
}

// AllowedURL is https, or http on 127.0.0.1 (tests). localhost is not.
func AllowedURL(u *url.URL) bool {
	if u == nil {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	return u.Scheme == "http" && u.Hostname() == "127.0.0.1"
}

// ValidBase accepts an empty string (use the default) or an https URL
// that ends with a slash. http is only allowed for 127.0.0.1.
func ValidBase(s string) error {
	if s == "" {
		return nil
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !AllowedURL(u) || !strings.HasSuffix(u.Path, "/") {
		return errors.New("update url must be https and end with /")
	}
	return nil
}

func hostOf(base string) string {
	u, err := url.Parse(base)
	if err != nil {
		return ""
	}
	return u.Host
}
