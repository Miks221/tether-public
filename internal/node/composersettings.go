package node

import (
	"encoding/json"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
)

// composerQueue is Cursor's two queue settings, as tether applies them.
// Default is what a new message does while a turn streams. Manual is which
// queue-row button is the highlighted one. Missing, unreadable and unknown
// values are Cursor's defaults: queue, and interrupt.
type composerQueue struct {
	Default string
	Manual  string
}

func defaultComposerQueue() composerQueue {
	return composerQueue{Default: "queue", Manual: "interrupt"}
}

// cursorUserSettingsPath is Cursor's user settings file, beside the default
// state database: macOS ~/Library/Application Support/Cursor/User/settings.json,
// Windows %APPDATA%/Cursor/User/settings.json. The node only reads it.
func cursorUserSettingsPath() string {
	dbPath := db.DefaultPath()
	if dbPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Dir(dbPath)), "settings.json")
}

func (n *Node) composerQueue() composerQueue {
	return readComposerQueue(n.composerSettingsPath())
}

// composerSettingsPath is the Cursor user settings file for this node.
// Tests pin cursorSettingsPath. A configured state database selects the
// settings.json beside it, so a Cursor with its own user-data directory is
// read there. Otherwise the platform default applies. Tests with neither pin
// do not read the machine's real file.
func (n *Node) composerSettingsPath() string {
	if n.cursorSettingsPinned || n.cursorSettingsPath != "" {
		return n.cursorSettingsPath
	}
	if n.cfg.Cursor.StateDB != "" {
		return filepath.Join(filepath.Dir(filepath.Dir(n.cfg.Cursor.StateDB)), "settings.json")
	}
	return cursorUserSettingsPath()
}

func readComposerQueue(path string) composerQueue {
	out := defaultComposerQueue()
	if path == "" {
		return out
	}
	raw, err := readCappedFile(path)
	if err != nil || len(raw) == 0 || len(raw) > 1<<20 {
		return out
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(stripJSONC(raw), &doc); err != nil {
		return out
	}
	if s, ok := jsonStringSetting(doc["cursor.composer.queueMessageDefaultBehavior"]); ok && knownQueueDefault(s) {
		out.Default = s
	}
	if s, ok := jsonStringSetting(doc["cursor.composer.queueManualSendBehavior2"]); ok && (s == "interrupt" || s == "steer") {
		out.Manual = s
	}
	return out
}

func knownQueueDefault(s string) bool {
	switch s {
	case "queue", "stop-and-send", "steer", "send":
		return true
	}
	return false
}

func jsonStringSetting(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// stripJSONC drops comments and trailing commas so a Cursor settings file
// decodes as JSON. Text inside strings is left as it is.
func stripJSONC(in []byte) []byte {
	var b strings.Builder
	b.Grow(len(in))
	inString := false
	escape := false
	for i := 0; i < len(in); i++ {
		c := in[i]
		var next byte
		if i+1 < len(in) {
			next = in[i+1]
		}
		if inString {
			b.WriteByte(c)
			if escape {
				escape = false
				continue
			}
			if c == '\\' {
				escape = true
				continue
			}
			if c == '"' {
				inString = false
			}
			continue
		}
		if c == '"' {
			inString = true
			b.WriteByte(c)
			continue
		}
		if c == '/' && next == '/' {
			for i+1 < len(in) && in[i+1] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && next == '*' {
			i += 2
			for i < len(in) {
				if in[i] == '*' && i+1 < len(in) && in[i+1] == '/' {
					i++
					break
				}
				i++
			}
			continue
		}
		if c == ',' {
			j := i + 1
			for j < len(in) && (in[j] == ' ' || in[j] == '\n' || in[j] == '\r' || in[j] == '\t') {
				j++
			}
			if j < len(in) && (in[j] == '}' || in[j] == ']') {
				continue
			}
		}
		b.WriteByte(c)
	}
	return []byte(b.String())
}
