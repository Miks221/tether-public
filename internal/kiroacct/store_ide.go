package kiroacct

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"

	"github.com/Miks221/tether-public/internal/fsutil"
)

const ideTokenName = "kiro-auth-token.json"

// ideSnapshot is the prior content of the desktop sign-in files.
type ideSnapshot struct {
	Token   []byte `json:"token,omitempty"`
	Reg     []byte `json:"reg,omitempty"`
	Profile []byte `json:"profile,omitempty"`
	HadTok  bool   `json:"had_token"`
	HadReg  bool   `json:"had_reg"`
	HadProf bool   `json:"had_profile"`
}

func readFileIf(path string) ([]byte, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, false
	}
	return b, true
}

// readIDESnapshot captures the desktop token, the Builder ID registration
// file (its name is fixed by the start URL) and the IDE profile file.
func readIDESnapshot(cacheDir, profilePath string) ideSnapshot {
	var s ideSnapshot
	s.Token, s.HadTok = readFileIf(filepath.Join(cacheDir, ideTokenName))
	s.Reg, s.HadReg = readFileIf(filepath.Join(cacheDir, clientIDHash()+".json"))
	if profilePath != "" {
		s.Profile, s.HadProf = readFileIf(profilePath)
	}
	return s
}

// writeIDE writes the desktop sign-in: for Builder ID the registration file
// first, then the watched token file; for social just the token file. When
// a profile path and arn are known, it refreshes the IDE profile so the app
// does not keep the previous account's profile.
func writeIDE(cacheDir, profilePath string, r refreshed) error {
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	tokenPath := filepath.Join(cacheDir, ideTokenName)
	if r.kind == KindBuilderID {
		reg, _ := json.MarshalIndent(map[string]any{
			"clientId": r.clientID, "clientSecret": r.clientSecret,
			"expiresAt": r.clientSecretExpiresAt.Format(time.RFC3339Nano),
		}, "", "  ")
		if err := fsutil.WriteFileAtomic(filepath.Join(cacheDir, clientIDHash()+".json"), reg, 0o600); err != nil {
			return err
		}
		tok, _ := json.MarshalIndent(map[string]any{
			"accessToken": r.accessToken, "refreshToken": r.refreshToken,
			"expiresAt": r.expiresAt.Format(time.RFC3339Nano), "clientIdHash": clientIDHash(),
			"authMethod": "IdC", "provider": "BuilderId", "region": r.region,
		}, "", "  ")
		if err := fsutil.WriteFileAtomic(tokenPath, tok, 0o600); err != nil {
			return err
		}
	} else {
		tok, _ := json.MarshalIndent(map[string]any{
			"accessToken": r.accessToken, "refreshToken": r.refreshToken,
			"expiresAt": r.expiresAt.Format(time.RFC3339Nano), "authMethod": "social",
			"provider": r.provider, "profileArn": r.profileArn,
		}, "", "  ")
		if err := fsutil.WriteFileAtomic(tokenPath, tok, 0o600); err != nil {
			return err
		}
	}
	if profilePath != "" && r.profileArn != "" {
		if _, err := os.Stat(filepath.Dir(profilePath)); err == nil {
			name := r.profileName
			if name == "" {
				name = r.provider
			}
			prof, _ := json.MarshalIndent(map[string]any{"arn": r.profileArn, "name": name}, "", "  ")
			_ = fsutil.WriteFileAtomic(profilePath, prof, 0o600) // cosmetic; the token carries auth
		}
	}
	return nil
}

// restoreIDE puts the desktop files back to the snapshot: a file present in
// the snapshot is rewritten, one absent from it is removed. Removing matters
// because a switch may have created a file the prior account did not have
// (e.g. a Builder ID registration file holding a client secret, after a
// social → Builder ID switch), and an undo must not leave it behind.
func restoreIDE(cacheDir, profilePath string, s ideSnapshot) error {
	if err := restoreFile(filepath.Join(cacheDir, ideTokenName), s.Token, s.HadTok); err != nil {
		return err
	}
	if err := restoreFile(filepath.Join(cacheDir, clientIDHash()+".json"), s.Reg, s.HadReg); err != nil {
		return err
	}
	if profilePath != "" {
		if err := restoreFile(profilePath, s.Profile, s.HadProf); err != nil {
			return err
		}
	}
	return nil
}

func restoreFile(path string, data []byte, had bool) error {
	if had {
		return fsutil.WriteFileAtomic(path, data, 0o600)
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// ideIdentity reports the desktop sign-in without exposing tokens.
func ideIdentity(cacheDir string) (kind, provider string, expires time.Time, present bool) {
	b, err := os.ReadFile(filepath.Join(cacheDir, ideTokenName))
	if err != nil {
		return "", "", time.Time{}, false
	}
	var m struct {
		AuthMethod string `json:"authMethod"`
		Provider   string `json:"provider"`
		ExpiresAt  string `json:"expiresAt"`
	}
	if json.Unmarshal(b, &m) != nil {
		return "", "", time.Time{}, false
	}
	exp, _ := time.Parse(time.RFC3339Nano, m.ExpiresAt)
	k := "social"
	if m.AuthMethod == "IdC" {
		k = "builder_id"
	}
	return k, m.Provider, exp, true
}
