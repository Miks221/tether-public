package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"

	"github.com/Miks221/tether-public/internal/protocol"
)

type directoryEntry struct {
	Name string `json:"name"`
	Path string `json:"path"`
}

type directoryResult struct {
	Path        string           `json:"path"`
	Parent      *string          `json:"parent"`
	Directories []directoryEntry `json:"directories"`
	Truncated   bool             `json:"truncated,omitempty"`
}

// fsDirectories is separately granted, and exposes only local directory names.
// Unlike fs.find it is a folder picker, not a recursive search of configured roots.
func (n *Node) fsDirectories(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		Path string `json:"path"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	if a.Path == "" {
		var err error
		a.Path, err = os.UserHomeDir()
		if err != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "home directory unavailable")
		}
	}
	path, err := localDirectory(a.Path, 0)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeBadRequest, "choose an existing absolute local folder")
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "folder is not accessible")
	}
	defer dir.Close()
	result := directoryResult{Path: path, Directories: []directoryEntry{}}
	if parent := filepath.Dir(path); parent != path {
		result.Parent = &parent
	}
	// Bound both the response and enumeration work in very large folders.
	for scanned := 0; scanned < 8192; {
		if ctx.Err() != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "folder request canceled")
		}
		entries, readErr := dir.ReadDir(128)
		scanned += len(entries)
		for _, entry := range entries {
			// Links are not followed during enumeration. A selected workspace
			// that is a link is resolved and checked by localDirectory instead.
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			if len(result.Directories) == 256 {
				result.Truncated = true
				break
			}
			result.Directories = append(result.Directories, directoryEntry{Name: entry.Name(), Path: filepath.Join(path, entry.Name())})
		}
		if result.Truncated || errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, protocol.NewError(protocol.CodeUnavailable, "folder is not accessible")
		}
		if scanned >= 8192 {
			result.Truncated = true
		}
	}
	sort.Slice(result.Directories, func(i, j int) bool { return result.Directories[i].Name < result.Directories[j].Name })
	return result, nil
}

// Resolve links one at a time, validating their targets before any access.
// This rejects network/device paths even when reached through a local link.
func localDirectory(path string, depth int) (string, error) {
	if depth > 40 || !localPathSyntax(path) {
		return "", os.ErrInvalid
	}
	path = filepath.Clean(path)
	volume := filepath.VolumeName(path)
	current := volume + string(filepath.Separator)
	if !localDirectoryVolume(path) {
		return "", os.ErrInvalid
	}
	parts := strings.FieldsFunc(strings.TrimPrefix(path, volume), func(r rune) bool { return r == rune(filepath.Separator) })
	for i, part := range parts {
		current = filepath.Join(current, part)
		info, err := os.Lstat(current)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(current)
			if err != nil {
				return "", err
			}
			if !filepath.IsAbs(target) {
				if strings.HasPrefix(target, `\`) || filepath.VolumeName(target) != "" {
					return "", os.ErrInvalid
				}
				target = filepath.Join(filepath.Dir(current), target)
			}
			if !localPathSyntax(target) {
				return "", os.ErrInvalid
			}
			return localDirectory(filepath.Join(append([]string{target}, parts[i+1:]...)...), depth+1)
		}
		if !info.IsDir() {
			return "", os.ErrInvalid
		}
	}
	return current, nil
}

func localPathSyntax(path string) bool {
	if path == "" || len(path) > 32768 || !filepath.IsAbs(path) || strings.ContainsFunc(path, unicode.IsControl) || strings.HasPrefix(path, `\`) || strings.HasPrefix(path, "//") || strings.HasPrefix(path, `/\`) {
		return false
	}
	return !strings.Contains(strings.TrimPrefix(path, filepath.VolumeName(path)), ":")
}
