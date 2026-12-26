package adapters

import "strings"

// How a desktop token is stored, as LoginShape reports it. Other packages
// match these words and do not keep their own copies of the prefixes.
const (
	ClassEncrypted   = "encrypted"
	ClassDeviceBound = "device-bound"
)

// LoginShape is how one Cursor version stores a desktop sign-in.
// Prefixes and key names stay in the version package; everyone else reads
// them from here.
type LoginShape struct {
	EncryptedPrefix          string
	DeviceBoundRefreshPrefix string
	IdentityKeys             []string
	// SubjectPrefix is the start of a JWT sub. An identity row is a subject
	// only when its value continues this prefix. Empty means those rows are
	// not subjects. The cached email is never a subject.
	SubjectPrefix string
	DeviceKeyRows []string
	TokenDeeplink bool
	// LoginHost and LoginPath are the browser login link this version will
	// hand to the owner. An empty host or an empty path refuses every https
	// link. A set host is matched whole. The path is decoded and must equal
	// LoginPath; a prefix is not enough.
	LoginHost string
	LoginPath string
}

// Encrypted reports whether token is an at-rest ciphertext for this version.
func (s LoginShape) Encrypted(token string) bool {
	return s.EncryptedPrefix != "" && strings.HasPrefix(token, s.EncryptedPrefix)
}

// DeviceBound reports whether refresh is tied to this computer's device key.
func (s LoginShape) DeviceBound(refresh string) bool {
	return s.DeviceBoundRefreshPrefix != "" && strings.HasPrefix(refresh, s.DeviceBoundRefreshPrefix)
}

// AccountID accepts value as a subject when it continues SubjectPrefix.
// A bare prefix, a value with whitespace, or an email is not a subject.
func (s LoginShape) AccountID(value string) (string, bool) {
	v := strings.TrimSpace(value)
	if s.SubjectPrefix == "" || strings.ContainsAny(v, " \t\r\n@") || len(v) <= len(s.SubjectPrefix) || !strings.HasPrefix(v, s.SubjectPrefix) {
		return "", false
	}
	return v, true
}

// TokenClass reports whether any registered version treats the pair as an
// encrypted desktop value or a device-bound refresh token. Device-bound wins
// when both match. The empty string means neither.
func TokenClass(access, refresh string) string {
	mu.RLock()
	defer mu.RUnlock()
	enc := false
	for _, a := range registry {
		if a.LoginShape == nil {
			continue
		}
		s := a.LoginShape()
		if s.DeviceBound(refresh) {
			return ClassDeviceBound
		}
		if s.Encrypted(access) || s.Encrypted(refresh) {
			enc = true
		}
	}
	if enc {
		return ClassEncrypted
	}
	return ""
}

// ShapeForTokens returns a registered shape that explains access and refresh.
func ShapeForTokens(access, refresh string) (LoginShape, bool) {
	mu.RLock()
	defer mu.RUnlock()
	var found LoginShape
	ok := false
	for _, a := range registry {
		if a.LoginShape == nil {
			continue
		}
		s := a.LoginShape()
		if !s.DeviceBound(refresh) && !s.Encrypted(access) && !s.Encrypted(refresh) {
			continue
		}
		if !ok || (len(s.IdentityKeys) > 0 && len(found.IdentityKeys) == 0) {
			found = s
			ok = true
		}
	}
	return found, ok
}

// DeviceKeyRows is the union of device-key rows named by registered versions.
func DeviceKeyRows() []string {
	mu.RLock()
	defer mu.RUnlock()
	seen := map[string]bool{}
	var out []string
	for _, a := range registry {
		if a.LoginShape == nil {
			continue
		}
		for _, k := range a.LoginShape().DeviceKeyRows {
			if k == "" || seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, k)
		}
	}
	return out
}
