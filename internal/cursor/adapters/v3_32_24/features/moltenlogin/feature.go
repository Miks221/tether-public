package moltenlogin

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
	loginproto "github.com/Miks221/tether-public/internal/cursor/adapters/moltenlogin"
)

const (
	Name      = loginproto.Name
	EngineRel = "molten/dist/engine/engine.cjs"
	ScriptRel = "molten/dist/engine/tether-molten-login.cjs"
	// engineHash is the full SHA-256 of Cursor 3.32.25 molten/dist/engine/engine.cjs.
	// testdata keeps that hash and the anchor neighborhood, not the file.
	engineHash  = "83fa4fc057363325b3a95850b8b01e3a61c1fd531a0ebeaeefcf7e82f3b1f165"
	fieldNeedle = "browserSignInListeners=new Set;"
	fieldArmed  = "browserSignInListeners=(require(\"./tether-molten-login.cjs\").attach(this),new Set);"
	openClause  = "console.log(`[engine] opening browser ${t} uuid=${e.uuid}`),this.openUrl(n)"
	openNeedle  = openClause + ",this.publish();"
	// publish stays outside ||, so an armed open still publishes and the
	// log plus openUrl clause stays byte-for-byte on the unarmed path.
	openArmed   = "require(\"./tether-molten-login.cjs\").opening(t,n)||(" + openClause + "),this.publish();"
	loginLoader = ";try{require(\"./tether-molten-login.cjs\")}catch{}\n"
)

//go:embed login.cjs
var loginTemplate string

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

// Feature is the 3.32.25 molten-login patch. 3.32.24 is not in Builds, so
// that install is unsupported-build and is not modified.
func Feature() adapters.Feature {
	mat := &material{}
	return adapters.Feature{
		Name:  Name,
		Files: []string{EngineRel},
		NewFiles: []adapters.NewFile{{
			Rel:  ScriptRel,
			Mode: 0o600,
		}},
		Builds: map[string]map[string]string{
			"3.32.25": {EngineRel: engineHash},
		},
		Anchor: func(rel string, original []byte) int {
			if rel != EngineRel {
				return 0
			}
			if bytes.Count(original, []byte(fieldNeedle)) != 1 || bytes.Count(original, []byte(openNeedle)) != 1 {
				return 0
			}
			return 1
		},
		Bind: func(url string, key []byte) { mat.set(url, key) },
		Transform: func(rel string, original []byte) ([]byte, error) {
			url, key := mat.get()
			if url == "" || len(key) != 32 {
				return nil, errors.New("molten-login: key is not bound")
			}
			switch rel {
			case EngineRel:
				return patchEngine(original)
			case ScriptRel:
				return render(url, key)
			default:
				return nil, errors.New("molten-login: unexpected file")
			}
		},
	}
}

func patchEngine(original []byte) ([]byte, error) {
	if bytes.Count(original, []byte(fieldNeedle)) != 1 || bytes.Count(original, []byte(openNeedle)) != 1 {
		return nil, errors.New("molten-login: anchor is not unique")
	}
	out := bytes.Replace(original, []byte(fieldNeedle), []byte(fieldArmed), 1)
	out = bytes.Replace(out, []byte(openNeedle), []byte(openArmed), 1)
	return append(out, []byte(loginLoader)...), nil
}

func render(url string, key []byte) ([]byte, error) {
	quoted, err := json.Marshal(url)
	if err != nil {
		return nil, err
	}
	s := strings.ReplaceAll(loginTemplate, "__KEY__", hex.EncodeToString(key))
	s = strings.ReplaceAll(s, "__URL__", string(quoted))
	s = strings.ReplaceAll(s, "__PROTOCOL__", strconv.Itoa(adapters.MoltenLoginProtocol))
	if strings.Contains(s, "__") {
		return nil, errors.New("molten-login: template placeholder left")
	}
	return []byte(s), nil
}
