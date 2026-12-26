package plugin

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// maxTree is the most bytes an install may copy. The hash covers those bytes.
const maxTree = 64 << 20

// maxTreeBytes is maxTree, split out so a test can lower it without writing
// 64 MiB. Production always starts from maxTree.
var maxTreeBytes int64 = maxTree

// TreeHash is the hex SHA-256 of the plugin directory.
//
// Every regular file is included, plugin.toml among them. Relative paths use
// forward slashes and are sorted. For each file the hash absorbs the path, a
// newline, the lowercase hex SHA-256 of the file's bytes, and a newline.
// Symlinks and other non-regular files are errors: they are not followed and
// not hashed. Two trees with the same files therefore hash the same, and any
// one-byte change changes the result.
func TreeHash(root string) (string, error) {
	files, err := walkFiles(root)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	var total int64
	for _, rel := range files {
		body, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			return "", err
		}
		total += int64(len(body))
		if total > maxTreeBytes {
			return "", fmt.Errorf("plugin is larger than 64 MiB")
		}
		sum := sha256.Sum256(body)
		fmt.Fprintf(h, "%s\n%x\n", rel, sum[:])
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// walkFiles lists regular files as slash-separated paths relative to root,
// sorted. A symlink anywhere in the walk is an error.
func walkFiles(root string) ([]string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", filepath.Base(root))
	}
	var files []string
	var total int64
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			rel, _ := filepath.Rel(root, p)
			return fmt.Errorf("symlink %s", filepath.ToSlash(rel))
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			rel, _ := filepath.Rel(root, p)
			return fmt.Errorf("not a regular file: %s", filepath.ToSlash(rel))
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		total += fi.Size()
		if total > maxTreeBytes {
			return fmt.Errorf("plugin is larger than 64 MiB")
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(files)
	return files, nil
}

// copyTree copies src onto dst. dst's parent must exist. Symlinks are refused
// and the total size is capped, same as the hash. The executable bit is kept
// so a Unix plugin binary still runs; other files are 0644.
func copyTree(src, dst string) error {
	files, err := walkFiles(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	var total int64
	for _, rel := range files {
		from := filepath.Join(src, filepath.FromSlash(rel))
		to := filepath.Join(dst, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
			return err
		}
		n, err := copyFile(from, to)
		total += n
		if total > maxTreeBytes {
			return fmt.Errorf("plugin is larger than 64 MiB")
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func copyFile(from, to string) (int64, error) {
	in, err := os.Open(from)
	if err != nil {
		return 0, err
	}
	defer in.Close()
	fi, err := in.Stat()
	if err != nil {
		return 0, err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a regular file", filepath.Base(from))
	}
	mode := os.FileMode(0o644)
	if fi.Mode()&0o111 != 0 {
		mode = 0o755
	}
	out, err := os.OpenFile(to, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
	if err != nil {
		return 0, err
	}
	n, copyErr := io.Copy(out, io.LimitReader(in, maxTreeBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		return n, copyErr
	}
	if n > maxTreeBytes {
		return n, fmt.Errorf("plugin is larger than 64 MiB")
	}
	if err := os.Chmod(to, mode); err != nil {
		return n, err
	}
	return n, closeErr
}
