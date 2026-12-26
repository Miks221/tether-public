package web

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/identity"
)

// storageCase is one case of testdata/storage.mjs.
type storageCase struct {
	Name   string            `json:"name"`
	Origin string            `json:"origin"`
	Items  map[string]string `json:"items"`
	Pin    string            `json:"pin,omitempty"`
}

// storageResult is what store.js made of a storageCase: the state the first
// load returned, the storage after it and after a second load, and after
// pinning the direct node's id.
type storageResult struct {
	Name   string            `json:"name"`
	State  json.RawMessage   `json:"state"`
	First  map[string]string `json:"first"`
	Second map[string]string `json:"second"`
	Same   bool              `json:"same"`
	Pinned map[string]string `json:"pinned"`
}

// v2State is tether.v2 as design D9 has it.
type v2State struct {
	Device struct {
		PK         string `json:"pk"`
		SK         string `json:"sk"`
		ID         string `json:"id"`
		KeyStorage string `json:"key_storage"`
		Name       string `json:"name"`
	} `json:"device"`
	Nodes []struct {
		ID   string `json:"id"`
		Pub  string `json:"pub"`
		Name string `json:"name"`
		URL  string `json:"url"`
		Via  string `json:"via"`
	} `json:"nodes"`
	Current string `json:"current"`
}

func runStorage(t *testing.T, cases []storageCase) map[string]storageResult {
	t.Helper()
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed; the JS storage checks run where it is")
	}
	spec, _ := json.Marshal(cases)
	path := filepath.Join(t.TempDir(), "cases.json")
	if err := os.WriteFile(path, spec, 0o600); err != nil {
		t.Fatal(err)
	}
	script, _ := filepath.Abs(filepath.Join("testdata", "storage.mjs"))
	store, _ := filepath.Abs(filepath.Join("app", "store.js"))
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nodeBin, script, store, path)
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("node storage.mjs: %v\n%s", err, stderr.String())
	}
	var results []storageResult
	if err := json.Unmarshal(out, &results); err != nil || len(results) != len(cases) {
		t.Fatalf("output %.2000s: %v", out, err)
	}
	byName := map[string]storageResult{}
	for _, r := range results {
		byName[r.Name] = r
	}
	return byName
}

func decodeV2(t *testing.T, name, raw string) v2State {
	t.Helper()
	var s v2State
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		t.Fatalf("%s: tether.v2 %q: %v", name, raw, err)
	}
	return s
}

// Migration drill (design D9): the tailnet page's tether.device (and
// tether.node) becomes tether.v2 with the device and one direct node, its
// key kept as exportable; the old keys are removed; loading again changes
// nothing; a node id unknown at migration is filled in by the first hello.
// A damaged old entry leaves nothing behind, and a migration cut short (old
// keys next to tether.v2) only removes the old keys.
func TestPWAStorageMigratesTheOldDevice(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	devID := identity.DeviceID(pub)
	nodeID := identity.DeviceID(newIdentity(t).Public())
	oldDevice, _ := json.Marshal(map[string]string{"device": devID, "secret": base64.StdEncoding.EncodeToString(priv), "name": "手机"})
	const origin = "http://node.example:7420"
	existing := `{"device":{"pk":"cGs=","id":"dev_KEPT","key_storage":"non-exportable"},"nodes":[],"current":""}`
	results := runStorage(t, []storageCase{
		{Name: "device-and-node", Origin: origin, Items: map[string]string{"tether.device": string(oldDevice), "tether.node": nodeID, "other": "x"}},
		{Name: "device-only", Origin: origin, Items: map[string]string{"tether.device": string(oldDevice)}, Pin: nodeID},
		{Name: "bad-node-id", Origin: origin, Items: map[string]string{"tether.device": string(oldDevice), "tether.node": "dev_lower"}},
		{Name: "cut-short", Origin: origin, Items: map[string]string{"tether.v2": existing, "tether.device": string(oldDevice), "tether.node": nodeID}},
		{Name: "damaged", Origin: origin, Items: map[string]string{"tether.device": "{not json", "tether.node": nodeID}},
		{Name: "no-secret", Origin: origin, Items: map[string]string{"tether.device": `{"device":"` + devID + `"}`}},
		{Name: "nothing", Origin: origin, Items: map[string]string{"other": "x"}},
	})

	check := func(name string, r storageResult, wantNode string) v2State {
		t.Helper()
		if len(r.First) != len(r.Second) || !reflect.DeepEqual(r.First, r.Second) || !r.Same {
			t.Fatalf("%s: a second load changed the storage: %v then %v", name, r.First, r.Second)
		}
		if _, ok := r.First["tether.device"]; ok {
			t.Fatalf("%s: tether.device is still there", name)
		}
		if _, ok := r.First["tether.node"]; ok {
			t.Fatalf("%s: tether.node is still there", name)
		}
		s := decodeV2(t, name, r.First["tether.v2"])
		d := s.Device
		if d.ID != devID || d.PK != base64.StdEncoding.EncodeToString(pub) || d.SK != base64.StdEncoding.EncodeToString(priv) || d.KeyStorage != "exportable" || d.Name != "手机" {
			t.Fatalf("%s: device %+v", name, d)
		}
		if len(s.Nodes) != 1 || s.Nodes[0].ID != wantNode || s.Nodes[0].Via != "direct" || s.Nodes[0].URL != origin || s.Nodes[0].Pub != "" || s.Current != wantNode {
			t.Fatalf("%s: nodes %+v, current %q", name, s.Nodes, s.Current)
		}
		var state v2State
		if err := json.Unmarshal(r.State, &state); err != nil || !reflect.DeepEqual(state, s) {
			t.Fatalf("%s: load returned %s, stored %s", name, r.State, r.First["tether.v2"])
		}
		return s
	}

	r := results["device-and-node"]
	check("device-and-node", r, nodeID)
	if r.First["other"] != "x" {
		t.Fatal("device-and-node: another key was touched")
	}

	r = results["device-only"]
	check("device-only", r, "")
	pinned := decodeV2(t, "device-only pinned", r.Pinned["tether.v2"])
	if len(pinned.Nodes) != 1 || pinned.Nodes[0].ID != nodeID || pinned.Current != nodeID || pinned.Nodes[0].Via != "direct" {
		t.Fatalf("device-only: after the first hello %+v", pinned)
	}

	check("bad-node-id", results["bad-node-id"], "")

	r = results["cut-short"]
	if r.First["tether.v2"] != existing || len(r.First) != 1 || !reflect.DeepEqual(r.First, r.Second) {
		t.Fatalf("cut-short: %v", r.First)
	}

	for _, name := range []string{"damaged", "no-secret"} {
		r = results[name]
		if len(r.First) != 0 || len(r.Second) != 0 || string(r.State) != "null" {
			t.Fatalf("%s: left %v, state %s", name, r.First, r.State)
		}
	}

	r = results["nothing"]
	if string(r.State) != "null" || !reflect.DeepEqual(r.First, map[string]string{"other": "x"}) {
		t.Fatalf("nothing: state %s, storage %v", r.State, r.First)
	}
}
