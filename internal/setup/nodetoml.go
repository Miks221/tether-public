package setup

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Miks221/tether-public/internal/config"
)

// ErrNeedsConfirm means node.toml already has a different relay url and
// replace was false. The file is left as it was.
var ErrNeedsConfirm = errors.New("relay url differs from node.toml")

// SetRelayURL writes url into node.toml. A missing [relay] table is
// appended, with name when name is not empty. An existing url line is
// replaced only when it differs and replace is true; the rest of the file,
// including comments, stays. After a write the file is loaded with the
// config loader and the previous bytes are put back if that load fails.
func SetRelayURL(path, url, name string, replace bool) (bool, error) {
	if err := (config.NodeRelay{URL: url}).Check(); err != nil {
		return false, err
	}
	if name != "" {
		if err := (config.NodeRelay{Name: name}).Check(); err != nil {
			return false, err
		}
	}
	return rewrite(path, func(text string) (string, bool, error) {
		lines := strings.Split(text, "\n")
		if start, end, ok := findSection(lines, "relay"); ok {
			for i := start + 1; i < end; i++ {
				v, yes := urlValue(lines[i])
				if yes && v != url && !replace {
					return text, false, ErrNeedsConfirm
				}
			}
		}
		return editRelay(text, url, name)
	})
}

// EnsurePushEnabled appends [push]\nenabled = true when node.toml has no
// [push] table. An existing table, whatever it says, is left alone.
func EnsurePushEnabled(path string) (bool, error) {
	return rewrite(path, func(text string) (string, bool, error) {
		lines := strings.Split(text, "\n")
		if _, _, ok := findSection(lines, "push"); ok {
			return text, false, nil
		}
		return appendBlock(text, "[push]\nenabled = true\n"), true, nil
	})
}

func editRelay(text, url, name string) (string, bool, error) {
	lines := strings.Split(text, "\n")
	start, end, ok := findSection(lines, "relay")
	if !ok {
		block := "[relay]\nurl = " + strconv.Quote(url) + "\n"
		if name != "" {
			block += "name = " + strconv.Quote(name) + "\n"
		}
		return appendBlock(text, block), true, nil
	}
	for i := start + 1; i < end; i++ {
		v, yes := urlValue(lines[i])
		if !yes {
			continue
		}
		if v == url {
			return text, false, nil
		}
		lines[i] = setURLLine(lines[i], url)
		return strings.Join(lines, "\n"), true, nil
	}
	lines = insertLine(lines, start+1, "url = "+strconv.Quote(url))
	return strings.Join(lines, "\n"), true, nil
}

func rewrite(path string, edit func(string) (string, bool, error)) (bool, error) {
	orig, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	next, changed, err := edit(string(orig))
	if err != nil || !changed || next == string(orig) {
		return false, err
	}
	mode := os.FileMode(0o600)
	if fi, statErr := os.Stat(path); statErr == nil {
		mode = fi.Mode().Perm()
	}
	if err := writeFileAtomic(path, []byte(next), mode); err != nil {
		return false, err
	}
	if _, err := config.Load(path); err != nil {
		if werr := writeFileAtomic(path, orig, mode); werr != nil {
			return false, fmt.Errorf("node.toml rejected (%v) and restoring it failed: %w", err, werr)
		}
		return false, fmt.Errorf("node.toml rejected, restored: %w", err)
	}
	return true, nil
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".node.toml.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	closed, done := false, false
	defer func() {
		if !closed {
			f.Close()
		}
		if !done {
			os.Remove(tmp)
		}
	}()
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Chmod(mode); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	closed = true
	// os.Rename replaces an existing file on Windows too (MOVEFILE_REPLACE_EXISTING)
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	done = true
	return nil
}

func setURLLine(line, url string) string {
	lead := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	return lead + "url = " + strconv.Quote(url) + trailingComment(line)
}

func trailingComment(line string) string {
	inSingle, inDouble, esc := false, false, false
	for i := 0; i < len(line); i++ {
		c := line[i]
		if inDouble {
			if esc {
				esc = false
				continue
			}
			if c == '\\' {
				esc = true
				continue
			}
			if c == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				inSingle = false
			}
			continue
		}
		switch c {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '#':
			j := i
			for j > 0 && (line[j-1] == ' ' || line[j-1] == '\t') {
				j--
			}
			return line[j:]
		}
	}
	return ""
}

func appendBlock(text, block string) string {
	if text != "" && !strings.HasSuffix(text, "\n") {
		text += "\n"
	}
	if text != "" && !strings.HasSuffix(text, "\n\n") {
		text += "\n"
	}
	if !strings.HasSuffix(block, "\n") {
		block += "\n"
	}
	return text + block
}

func insertLine(lines []string, i int, line string) []string {
	if i < 0 {
		i = 0
	}
	if i > len(lines) {
		i = len(lines)
	}
	lines = append(lines, "")
	copy(lines[i+1:], lines[i:])
	lines[i] = line
	return lines
}

// findSection returns the line range of [name]: start is the header,
// end is the next header or len(lines).
func findSection(lines []string, name string) (start, end int, ok bool) {
	start = -1
	for i, line := range lines {
		n, is := sectionName(line)
		if !is {
			continue
		}
		if start >= 0 {
			return start, i, true
		}
		if n == name {
			start = i
		}
	}
	if start >= 0 {
		return start, len(lines), true
	}
	return 0, 0, false
}

func sectionName(line string) (string, bool) {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return "", false
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	// An array table ends the table above it. It is not itself [name].
	if strings.HasPrefix(s, "[[") && strings.HasSuffix(s, "]]") {
		return "", true
	}
	if len(s) < 3 || s[0] != '[' || s[len(s)-1] != ']' {
		return "", false
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" || strings.Contains(inner, "[") {
		return "", false
	}
	return inner, true
}

func urlValue(line string) (string, bool) {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "#") {
		return "", false
	}
	if i := strings.IndexByte(s, '#'); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	key, rest, ok := strings.Cut(s, "=")
	if !ok || strings.TrimSpace(key) != "url" {
		return "", false
	}
	v := strings.TrimSpace(rest)
	if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
		u, err := strconv.Unquote(v)
		if err != nil {
			return "", false
		}
		return u, true
	}
	if len(v) >= 2 && v[0] == '\'' && v[len(v)-1] == '\'' {
		return v[1 : len(v)-1], true
	}
	return v, true
}
