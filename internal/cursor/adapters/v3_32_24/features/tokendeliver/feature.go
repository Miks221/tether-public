package tokendeliver

import (
	"bytes"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

const (
	Name      = "token-deliver"
	HostRel   = "molten/dist/electron-main/host.cjs"
	ScriptRel = "molten/dist/electron-main/tether-token-deliver.cjs"
	// hostHash is the full SHA-256 of Cursor 3.32.25 molten/dist/electron-main/host.cjs.
	// testdata keeps that hash and the anchor neighborhood, not the file.
	hostHash = "2b8b65a23e6ad7d11f2f43efdaa7050f97665473eac31cefe77666e9ea5ecc06"
	// hostNeedle is the one molten:store-cursor-session handler. The line
	// stays as Cursor wrote it. The loader at the end of the file attaches
	// a function that reads Cf when a deliver arrives, not when the file
	// is evaluated. A weaker writer is not a substitute.
	hostNeedle = `let s=Tv(r,jh);if(s!==void 0){Cf?.store(s);return}`
	// HostLoader is the statement appended to host.cjs. It is exported so a
	// test can execute this text rather than a retyped copy.
	HostLoader = "\n" + `;try{require("./tether-token-deliver.cjs").attach(function(s){if(!(typeof Cf=="object"&&Cf&&typeof Cf.store=="function"))throw new Error("no-store");return Cf.store(s)})}catch{}` + "\n"
)

//go:embed deliver.cjs
var deliverTemplate string

type material struct {
	mu  sync.Mutex
	url string
	key []byte
}

func (m *material) get() (string, []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.url, append([]byte(nil), m.key...)
}

func (m *material) set(url string, key []byte) {
	m.mu.Lock()
	m.url = url
	m.key = append([]byte(nil), key...)
	m.mu.Unlock()
}

// Feature is the 3.32.25 host hot-switch patch. A missing anchor is
// unsupported-build. More than one anchor fails the feature. Neither case
// rewrites host.cjs, and neither looks for a weaker writer.
func Feature() adapters.Feature {
	mat := &material{}
	return adapters.Feature{
		Name:            Name,
		MissUnsupported: true,
		Files:           []string{HostRel},
		NewFiles: []adapters.NewFile{{
			Rel:  ScriptRel,
			Mode: 0o600,
		}},
		Builds: map[string]map[string]string{
			"3.32.25": {HostRel: hostHash},
		},
		Anchor: func(rel string, original []byte) int {
			if rel != HostRel {
				return 0
			}
			return bytes.Count(original, []byte(hostNeedle))
		},
		Bind: func(url string, key []byte) { mat.set(url, key) },
		Transform: func(rel string, original []byte) ([]byte, error) {
			url, key := mat.get()
			if url == "" || len(key) != 32 {
				return nil, errors.New("token-deliver: key is not bound")
			}
			switch rel {
			case HostRel:
				return patchHost(original)
			case ScriptRel:
				return render(url, key)
			default:
				return nil, errors.New("token-deliver: unexpected file")
			}
		},
	}
}

func patchHost(original []byte) ([]byte, error) {
	if bytes.Count(original, []byte(hostNeedle)) != 1 {
		return nil, errors.New("token-deliver: anchor is not unique")
	}
	return append(append([]byte{}, original...), []byte(HostLoader)...), nil
}

func refuseLiterals() (device, encrypted string, err error) {
	a, ok := adapters.For("3.32.25")
	if !ok || a.LoginShape == nil {
		return "", "", errors.New("token-deliver: refuse prefixes are not registered")
	}
	s := a.LoginShape()
	if s.DeviceBoundRefreshPrefix == "" || s.EncryptedPrefix == "" {
		return "", "", errors.New("token-deliver: refuse prefixes are not registered")
	}
	d, err := json.Marshal(s.DeviceBoundRefreshPrefix)
	if err != nil {
		return "", "", err
	}
	e, err := json.Marshal(s.EncryptedPrefix)
	if err != nil {
		return "", "", err
	}
	return string(d), string(e), nil
}

func render(url string, key []byte) ([]byte, error) {
	quoted, err := json.Marshal(url)
	if err != nil {
		return nil, err
	}
	device, encrypted, err := refuseLiterals()
	if err != nil {
		return nil, err
	}
	s := strings.ReplaceAll(deliverTemplate, "__KEY__", hex.EncodeToString(key))
	s = strings.ReplaceAll(s, "__URL__", string(quoted))
	s = strings.ReplaceAll(s, "__PROTOCOL__", strconv.Itoa(adapters.MoltenLoginProtocol))
	s = strings.ReplaceAll(s, "__REFUSE_DEVICE__", device)
	s = strings.ReplaceAll(s, "__REFUSE_ENCRYPTED__", encrypted)
	if strings.Contains(s, "__") {
		return nil, errors.New("token-deliver: template placeholder left")
	}
	return []byte(s), nil
}
