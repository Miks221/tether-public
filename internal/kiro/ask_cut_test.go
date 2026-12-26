package kiro_test

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/Miks221/tether-public/internal/kiro"
)

// The phone page does not approve from its screen a command it may not show
// whole: a title or command of nearly as many bytes as the node cuts at is
// taken as a part of what was asked (web/app/hosts.js, askShortened). That
// holds while the page's number is the node's limit and a cut leaves at
// least three bytes less than the limit.
func TestAskCutIsWhatThePageTakesItFor(t *testing.T) {
	raw, err := os.ReadFile("../../web/app/hosts.js")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`export const NODE_CUT = (\d+);`).FindSubmatch(raw)
	if m == nil {
		t.Fatal("web/app/hosts.js has no NODE_CUT")
	}
	limit, _ := strconv.Atoi(string(m[1]))

	parse := func(command string) kiro.Ask {
		t.Helper()
		quoted, _ := json.Marshal(command)
		params := `{"sessionId":"` + sess + `","toolCall":{"toolCallId":"tc1","title":` + string(quoted) + `,"kind":"execute","rawInput":{"command":` + string(quoted) + `}},"options":[{"optionId":"allow","name":"Allow","kind":"allow_once"}]}`
		ask, ok := kiro.ParseAsk(kiro.Incoming{Method: "session/request_permission", Request: true, Params: json.RawMessage(params)})
		if !ok {
			t.Fatal("not read as an ask")
		}
		return ask
	}
	for name, command := range map[string]string{
		"ascii":      strings.Repeat("a", limit*2),
		"two bytes":  strings.Repeat("é", limit),
		"three":      strings.Repeat("好", limit),
		"four bytes": strings.Repeat("😀", limit),
		"spaces":     strings.Repeat("go test ", limit),
	} {
		ask := parse(command)
		for field, got := range map[string]string{"detail": ask.Detail, "title": ask.Title} {
			if n := len(got); n > limit || n < limit-3 {
				t.Errorf("%s: the cut %s is %d bytes; the page takes %d to %d for a cut (limit %d)", name, field, n, limit-3, limit, limit)
			}
		}
	}
	if ask := parse(strings.Repeat("a", limit-4)); len(ask.Detail) != limit-4 {
		t.Errorf("a command below the limit was changed: %d bytes", len(ask.Detail))
	}
}
