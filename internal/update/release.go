package update

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

// releasePlatforms are the files a signed manifest may list. A missing
// file is omitted. Windows carries the .exe suffix.
var releasePlatforms = []string{"darwin-arm64", "darwin-amd64", "linux-amd64", "linux-arm64", "windows-amd64"}

// Keygen writes a new ed25519 private key as PKCS#8 PEM to path (mode
// 0600). An existing file is refused. The return value is the raw public
// key, standard base64.
func Keygen(path string) (string, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return "", err
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return "", err
	}
	block := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return "", err
	}
	_, werr := f.Write(block)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(path)
		if werr != nil {
			return "", werr
		}
		return "", cerr
	}
	return base64.StdEncoding.EncodeToString(pub), nil
}

// Sign reads the release files in dir, writes manifest.json and
// manifest.json.sig, and signs the manifest bytes with the PKCS#8 key at
// keyPath. A key file that is group- or world-readable is refused, except
// on Windows where the mode bits are not meaningful.
func Sign(keyPath, version string, serial int64, dir string, now time.Time) error {
	if err := keyMode(keyPath); err != nil {
		return err
	}
	priv, err := readPrivate(keyPath)
	if err != nil {
		return err
	}
	if !versionOK.MatchString(version) || serial < 1 {
		return errors.New("version or serial is not usable")
	}
	files := map[string]File{}
	for _, plat := range releasePlatforms {
		name := "tether-" + plat
		if plat == "windows-amd64" {
			name += ".exe"
		}
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
			return errors.New(name + " is not a regular file")
		}
		sum, size, err := hashFile(path)
		if err != nil {
			return err
		}
		files[plat] = File{Name: name, Size: size, SHA256: sum}
	}
	if len(files) == 0 {
		return errors.New("no release files in " + filepath.Base(dir))
	}
	if now.IsZero() {
		now = time.Now()
	}
	raw, err := json.Marshal(Manifest{
		Schema: 1, Product: "tether", Version: version, Serial: serial,
		Published: Stamp(now), Files: files,
	})
	if err != nil {
		return err
	}
	sig := base64.StdEncoding.EncodeToString(ed25519.Sign(priv, raw)) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), raw, 0o644); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "manifest.json.sig"), []byte(sig), 0o644)
}

func keyMode(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&0o077 != 0 {
		return errors.New("key file is readable by others")
	}
	return nil
}

func readPrivate(path string) (ed25519.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, errors.New("key file is not a PEM private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("key file is not a PKCS#8 private key")
	}
	priv, ok := k.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("key file is not an ed25519 private key")
	}
	return priv, nil
}

func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
