package antigravity

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"sync"
	"time"
)

const (
	hubFileMax  = 4 << 10
	maxTokenLen = 256
)

// CacheTTL is how long a discovered hub is reused. Tests shorten it.
var CacheTTL = 5 * time.Second

// ProcessOK reports whether pid is this user's language_server. Tests replace it.
var ProcessOK = languageServerRunning

var (
	hubSkipOnce sync.Map
	hubSkipWarn = func(path string) {
		slog.Warn("antigravity hub file skipped", "path", path)
	}
)

// Hub finds the local Antigravity language_server from daemon/hub_*.json.
type Hub struct {
	Dir string

	mu     sync.Mutex
	cached *Info
	until  time.Time
}

type Info struct {
	HTTPPort int
	Token    string
	PID      int
	Version  string
	Path     string
}

type hubFile struct {
	PID       int    `json:"pid"`
	HTTPSPort int    `json:"httpsPort"`
	HTTPPort  int    `json:"httpPort"`
	LSVersion string `json:"lsVersion"`
	CSRFToken string `json:"csrfToken"`
}

var (
	errHubMissing = errors.New("antigravity hub not found")
	errHubDenied  = errors.New("antigravity hub file refused")
)

func (h *Hub) Invalidate() {
	h.mu.Lock()
	h.cached = nil
	h.until = time.Time{}
	h.mu.Unlock()
}

func (h *Hub) Discover() (*Info, error) {
	h.mu.Lock()
	if h.cached != nil && time.Now().Before(h.until) {
		info := *h.cached
		h.mu.Unlock()
		return &info, nil
	}
	h.mu.Unlock()

	dir := h.Dir
	if dir == "" {
		return nil, errHubMissing
	}
	info, err := readHubDir(dir)
	if err != nil {
		h.Invalidate()
		return nil, err
	}
	h.mu.Lock()
	h.cached = info
	h.until = time.Now().Add(CacheTTL)
	h.mu.Unlock()
	return info, nil
}

func readHubDir(dir string) (*Info, error) {
	if err := checkHubDir(dir); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errHubMissing
		}
		return nil, errHubMissing
	}
	var last *Info
	var lastMod time.Time
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < 9 || name[:4] != "hub_" || name[len(name)-5:] != ".json" {
			continue
		}
		path := dir + string(os.PathSeparator) + name
		info, err := readHubFile(path)
		if err != nil {
			continue
		}
		fi, err := os.Lstat(path)
		mod := time.Time{}
		if err == nil {
			mod = fi.ModTime()
		}
		if last == nil || mod.After(lastMod) {
			last, lastMod = info, mod
		}
	}
	if last == nil {
		return nil, errHubMissing
	}
	return last, nil
}

func readHubFile(path string) (*Info, error) {
	f, fi, err := openHubFile(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !fi.Mode().IsRegular() {
		return nil, errHubDenied
	}
	if fi.Size() > hubFileMax || fi.Size() <= 0 {
		return nil, errHubDenied
	}
	if err := checkHubFileOwner(path, fi); err != nil {
		noteHubSkip(path)
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, hubFileMax+1))
	if err != nil {
		return nil, errHubMissing
	}
	if len(raw) > hubFileMax {
		return nil, errHubDenied
	}
	var hf hubFile
	if err := json.Unmarshal(raw, &hf); err != nil {
		return nil, errHubDenied
	}
	if hf.PID <= 0 || hf.HTTPPort <= 0 || hf.HTTPPort > 65535 || hf.CSRFToken == "" || len(hf.CSRFToken) > maxTokenLen {
		return nil, errHubDenied
	}
	if !ProcessOK(hf.PID) {
		return nil, errHubDenied
	}
	hubSkipOnce.Delete(path)
	return &Info{
		HTTPPort: hf.HTTPPort,
		Token:    hf.CSRFToken,
		PID:      hf.PID,
		Version:  hf.LSVersion,
		Path:     path,
	}, nil
}

func noteHubSkip(path string) {
	if _, loaded := hubSkipOnce.LoadOrStore(path, struct{}{}); loaded {
		return
	}
	hubSkipWarn(path)
}

func hubURL(port int, method string) string {
	return "http://127.0.0.1:" + strconv.Itoa(port) + "/exa.language_server_pb.LanguageServerService/" + method
}

func ownerHint(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, errHubDenied) {
		return "refused"
	}
	return "missing"
}

func fmtHubErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, errHubDenied) {
		return fmt.Errorf("antigravity hub refused")
	}
	if errors.Is(err, errHubMissing) {
		return fmt.Errorf("antigravity hub not found")
	}
	return fmt.Errorf("antigravity hub not found")
}
