package cursoracct

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/adapters"
)

// ShapeFor is the login layout of a Cursor version. An empty or unknown
// version is the plaintext layout that still accepts a token deeplink.
// Callers that can read an install pass that version instead of "".
func ShapeFor(version string) adapters.LoginShape {
	if a, ok := adapters.For(version); ok && a.LoginShape != nil {
		return a.LoginShape()
	}
	return adapters.LoginShape{TokenDeeplink: true}
}

// versionNow is the configured version, or what Installed reports when that
// is empty. Installed is the existing install probe, called on each use so
// a Cursor upgrade is seen without restarting tether.
func (d *Desktop) versionNow() string {
	if d == nil {
		return ""
	}
	if v := strings.TrimSpace(d.Version); v != "" {
		return v
	}
	if d.Installed != nil {
		return strings.TrimSpace(d.Installed())
	}
	return ""
}

func (d *Desktop) shape() adapters.LoginShape {
	if d != nil && d.Shape != nil {
		return *d.Shape
	}
	if v := d.versionNow(); v != "" {
		return ShapeFor(v)
	}
	return adapters.LoginShape{TokenDeeplink: true}
}

// shapeFor prefers the desktop's own layout. A desktop that has not named
// one still recognises a stored ciphertext by the registered layouts, and
// keeps its own deeplink flag.
func (d *Desktop) shapeFor(access, refresh string) adapters.LoginShape {
	sh := d.shape()
	if sh.EncryptedPrefix != "" || sh.DeviceBoundRefreshPrefix != "" || len(sh.IdentityKeys) > 0 {
		return sh
	}
	if alt, ok := adapters.ShapeForTokens(access, refresh); ok {
		alt.TokenDeeplink = sh.TokenDeeplink
		return alt
	}
	return sh
}

func membershipID(sh adapters.LoginShape, rows map[string]string) string {
	for _, k := range sh.IdentityKeys {
		if id, ok := sh.AccountID(rows[k]); ok {
			return id
		}
	}
	return ""
}

func (d *Desktop) identity(rows map[string]string) (id, email, digest string, known bool) {
	access, refresh := rows[keyAccess], rows[keyRefresh]
	if access == "" && refresh == "" {
		return "", "", "", false
	}
	sh := d.shapeFor(access, refresh)
	email = strings.TrimSpace(rows[keyEmail])
	enc := sh.Encrypted(access) || sh.Encrypted(refresh)
	if c, good := parseJWT(access); good && !enc {
		id = c.Sub
	} else if enc || sh.DeviceBound(refresh) {
		id = membershipID(sh, rows)
	}
	if id == "" {
		// No subject shape on the membership row. The email stays a display
		// name. The refresh digest stays empty so a rewritten ciphertext is
		// not taken as a confirmed subject.
		return "", email, "", false
	}
	return id, email, tokenDigest(refresh), true
}

func tokenDigest(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func refuseStored(sh adapters.LoginShape, access, refresh string) error {
	switch {
	case sh.DeviceBound(refresh), adapters.TokenClass(access, refresh) == adapters.ClassDeviceBound:
		return ErrDeviceBound
	case sh.Encrypted(access), sh.Encrypted(refresh), adapters.TokenClass(access, refresh) == adapters.ClassEncrypted:
		return ErrEncrypted
	}
	return nil
}

func deviceKeySet(sh adapters.LoginShape) map[string]bool {
	drop := map[string]bool{}
	for _, k := range sh.DeviceKeyRows {
		if k != "" {
			drop[k] = true
		}
	}
	for _, k := range adapters.DeviceKeyRows() {
		if k != "" {
			drop[k] = true
		}
	}
	return drop
}
