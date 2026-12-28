package codex

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFollowUpMode(t *testing.T) {
	paths := Paths{Home: t.TempDir()}
	for _, test := range []struct{ config, want string }{
		{"", "steer"},
		{"[desktop]\nfollowUpQueueMode = 'queue'", "queue"},
		{"desktop.followUpQueueMode = 'interrupt'", "steer"},
		{"[desktop]\nfollowUpQueueMode = 'steer'", "steer"},
		{"[desktop]\nfollowUpQueueMode = 'unknown'", ""},
		{"[desktop", ""},
	} {
		if err := os.WriteFile(filepath.Join(paths.Home, "config.toml"), []byte(test.config), 0600); err != nil {
			t.Fatal(err)
		}
		mode, err := paths.FollowUpMode()
		if mode != test.want || (err != nil) != (test.want == "") {
			t.Fatal(test.config, mode, err)
		}
	}
}

func TestQueueRichInput(t *testing.T) {
	var item queuedInput
	for _, input := range []string{
		`[{"type":"text","text":"read"},{"type":"localImage","path":"private"}]`,
		`[{"type":"text","text":"read","text_elements":[{"range":{}}]}]`,
		`[{"type":"mention","path":"private"}]`,
	} {
		if err := json.Unmarshal([]byte(`{"input":`+input+`}`), &item); err != nil {
			t.Fatal(err)
		}
		row := item.row()
		if row.Editable || strings.Contains(row.Text, "private") {
			t.Fatal("unsafe queue projection")
		}
		if err := (&FirstTurn{}).changeQueue(t.Context(), idB, []QueueRow{row}, QueueRequest{Action: "edit", Text: "replace", Expected: row.Text}); !errors.Is(err, ErrQueueChanged) {
			t.Fatal(err)
		}
	}
}
