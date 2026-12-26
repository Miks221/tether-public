package relay

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

func TestPairableListsOpenWindowsOnly(t *testing.T) {
	a, b := newIdentity(t), newIdentity(t)
	h := newHarness(t, []*identity.Identity{a, b}, nil)
	na, nb := h.node(a), h.node(b)
	_ = nb
	url := "http" + strings.TrimPrefix(h.base, "ws") + "/relay/v1/pairable"
	list := func() []string {
		t.Helper()
		res, err := http.Get(url)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("cache: %q", res.Header.Get("Cache-Control"))
		}
		var body struct {
			Nodes []struct {
				ID  string `json:"id"`
				Key string `json:"key"`
			} `json:"nodes"`
		}
		if err := json.NewDecoder(res.Body).Decode(&body); err != nil {
			t.Fatal(err)
		}
		var ids []string
		for _, n := range body.Nodes {
			if n.ID == a.ID() && n.Key != base64.StdEncoding.EncodeToString(a.Public()) {
				t.Fatalf("key of %s: %s", n.ID, n.Key)
			}
			ids = append(ids, n.ID)
		}
		return ids
	}
	if got := list(); len(got) != 0 {
		t.Fatalf("no window open: %v", got)
	}
	until := time.Now().Add(time.Hour).Unix()
	na.send(map[string]any{"v": 1, "pairing_until": until})
	eventually(t, "a's window", func() bool { return h.pairingWindow(a.ID()) == until })
	if got := list(); len(got) != 1 || got[0] != a.ID() {
		t.Fatalf("a only: %v", got)
	}
	if res, err := http.Post(url, "application/json", nil); err != nil || res.StatusCode != http.StatusNotFound {
		t.Fatalf("POST must 404: %v %v", res, err)
	}
}
