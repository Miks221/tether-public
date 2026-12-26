package approval

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"

	"github.com/Miks221/tether-public/internal/fsutil"
)

// Mode is the owner's recorded choice. Missing approval.json is Default:
// gate when a qualified device exists, otherwise run the managed action
// and attach NoticeNoPhone.
const (
	ModeDefault Mode = "default"
	ModeOn      Mode = "on"
	ModeOff     Mode = "off"
)

// Mode is one of ModeDefault, ModeOn, ModeOff.
type Mode string

// SwitchFile is approval.json. The file existing is an explicit choice;
// missing is ModeDefault.
type SwitchFile struct {
	On bool `json:"on"`
}

// LoadSwitch reads path. A missing file is Default with no error. A file
// that cannot be read or parsed is also Default (gate when a qualified
// device exists); only an explicit {"on":false} turns the gate off.
func LoadSwitch(path string) (Mode, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ModeDefault, nil
	}
	if err != nil {
		return ModeDefault, err
	}
	var f SwitchFile
	if err := json.Unmarshal(raw, &f); err != nil {
		return ModeDefault, fmt.Errorf("approval: parse switch: %w", err)
	}
	if f.On {
		return ModeOn, nil
	}
	return ModeOff, nil
}

// SaveSwitch writes an explicit on/off choice at 0600.
func SaveSwitch(path string, on bool) error {
	raw, err := json.Marshal(SwitchFile{On: on})
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(path, raw, 0o600)
}

// WriteReadme writes README-tether-security.txt next to devices.json
// (0644, overwritten). It holds no secrets.
func WriteReadme(path string) error {
	return fsutil.WriteFileAtomic(path, []byte(AgentNotice+"\n"), 0o644)
}
