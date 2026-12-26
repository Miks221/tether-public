package loginsync

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"math"
	"os"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/fsutil"
)

type cursorStore struct{ desktop, target, version string }

// ReadDesktop reads the version-mapped desktop login without modifying it.
func (s *cursorStore) ReadDesktop(ctx context.Context) (credentials, error) {
	adapter, ok := adapters.For(s.version)
	if !ok || adapter.LoginMapping == nil {
		return credentials{problem: UnsupportedStore}, nil
	}
	st, err := os.Lstat(s.desktop)
	if os.IsNotExist(err) {
		return credentials{}, nil
	}
	if err != nil {
		return credentials{}, errStore
	}
	if !st.Mode().IsRegular() {
		return credentials{present: true, problem: SourceInvalid}, nil
	}
	r, err := db.Open(s.desktop, adapter.LoginMapping(), nil)
	if err != nil {
		return credentials{}, errStore
	}
	defer r.Close()
	a, err := r.ReadAuth(ctx)
	if err != nil {
		return credentials{present: true, problem: SourceInvalid}, nil
	}
	switch adapters.TokenClass(a.AccessToken, a.RefreshToken) {
	case adapters.ClassEncrypted:
		return credentials{present: true, problem: SourceEncrypted}, nil
	case adapters.ClassDeviceBound:
		return credentials{present: true, problem: SourceDeviceBound}, nil
	}
	c := cursorCredentials(a.AccessToken, a.RefreshToken)
	c.email = a.Email
	return c, nil
}

func jwt(token string) (string, time.Time, bool) {
	p := strings.Split(token, ".")
	if len(p) != 3 || p[0] == "" || p[1] == "" || p[2] == "" || len(token) > 1<<20 {
		return "", time.Time{}, false
	}
	b, err := base64.RawURLEncoding.DecodeString(p[1])
	if err != nil {
		return "", time.Time{}, false
	}
	var v struct {
		Type string  `json:"type"`
		Sub  string  `json:"sub"`
		Exp  float64 `json:"exp"`
	}
	if json.Unmarshal(b, &v) != nil || v.Type != "session" || strings.TrimSpace(v.Sub) == "" || v.Exp <= 0 || v.Exp >= float64(math.MaxInt64) || math.IsNaN(v.Exp) || math.IsInf(v.Exp, 0) {
		return "", time.Time{}, false
	}
	sec, frac := math.Modf(v.Exp)
	return v.Sub, time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}

func cursorCredentials(access, refresh string) credentials {
	c := credentials{present: access != "" || refresh != "", access: access, refresh: refresh}
	if strings.TrimSpace(access) == "" || strings.TrimSpace(refresh) == "" {
		c.problem = SourceMissing
		return c
	}
	a, ae, ok := jwt(access)
	r, re, rok := jwt(refresh)
	if !ok || !rok || a != r {
		c.problem = SourceInvalid
		return c
	}
	c.identity = a
	c.expires = ae
	if re.Before(ae) {
		c.expires = re
	}
	return c
}

func (s *cursorStore) readCLI() (credentials, map[string]json.RawMessage, []byte, error) {
	b, err := readFile(s.target)
	if os.IsNotExist(err) {
		return credentials{}, map[string]json.RawMessage{}, nil, nil
	}
	if err != nil {
		return credentials{}, nil, nil, errStore
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(b, &fields) != nil || fields == nil {
		return credentials{present: true, problem: TargetUnrecognized}, map[string]json.RawMessage{}, b, nil
	}
	var a, r string
	var ae, re error
	if raw, ok := fields["accessToken"]; ok {
		ae = json.Unmarshal(raw, &a)
	}
	if raw, ok := fields["refreshToken"]; ok {
		re = json.Unmarshal(raw, &r)
	}
	c := cursorCredentials(a, r)
	c.present = true
	if ae != nil || re != nil || ((a != "" || r != "") && c.problem != "") {
		c.problem = TargetUnrecognized
	}
	return c, fields, b, nil
}

// ReadCLI classifies the CLI file, preserving unknown credential formats.
func (s *cursorStore) ReadCLI(context.Context) (credentials, error) {
	c, _, _, err := s.readCLI()
	return c, err
}

// WriteCLI merges credentials only while the original file remains unchanged.
func (s *cursorStore) WriteCLI(ctx context.Context, source credentials, allow func(credentials) bool) error {
	if ctx.Err() != nil {
		return errStore
	}
	current, fields, original, err := s.readCLI()
	if err != nil {
		return err
	}
	if !allow(current) {
		return errChanged
	}
	fields["accessToken"], _ = json.Marshal(source.access)
	fields["refreshToken"], _ = json.Marshal(source.refresh)
	b, err := json.MarshalIndent(fields, "", "  ")
	if err != nil {
		return errStore
	}
	latest, err := readFile(s.target)
	if os.IsNotExist(err) {
		if current.present {
			return errChanged
		}
	} else if err != nil {
		return errStore
	} else if !current.present || !bytes.Equal(original, latest) {
		return errChanged
	}
	if err = fsutil.WriteFileAtomic(s.target, b, 0600); err != nil {
		return errStore
	}
	return nil
}
