package main

// nodes.json, next to identity.json (mode 0600), records the id of every
// node this computer reaches with --node: a JSON array of {url, id, via},
// via "direct" for a node's tailnet entry. Requests are signed for the id
// recorded for the URL, and a node there that names itself otherwise is sent
// nothing until this computer pairs with it again. tether pair --node records
// the id the node answers with; a computer paired before nodes named
// themselves records the id of its first hello.
//
// A node reached through a relay (--relay, --node-id) has an entry with via
// "relay", the relay's https:// URL, and the node's key and display name
// from the pairing link that tether pair --link took: the end-to-end
// handshake pins that key.

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/client"
	"github.com/Miks221/tether-public/internal/identity"
)

const (
	viaDirect = "direct" // through the node's tailnet entry
	viaRelay  = "relay"  // through a relay, end to end
)

// nodesFile is nodes.json at its path: the client's record of which node is
// at which URL (client.Pins).
type nodesFile string

// Pin checks id against the node recorded for base, recording it when base
// has none yet.
func (f nodesFile) Pin(base *url.URL, id string) error { return pinNode(string(f), base, id) }

// knownNode is one entry of nodes.json.
type knownNode struct {
	URL  string `json:"url"`
	ID   string `json:"id"`
	Via  string `json:"via"`
	Key  string `json:"key,omitempty"`  // via relay: the node's key, base64
	Name string `json:"name,omitempty"` // via relay: the node's display name
}

// loadNodes reads nodes.json; a missing file is an empty list. A file that
// cannot be used is an error, so a recorded id is never silently dropped.
func loadNodes(path string) ([]knownNode, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("node ids: %w", err)
	}
	var list []knownNode
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("node ids: %s: %w", path, err)
	}
	for _, k := range list {
		if !client.ValidNodeID(k.ID) {
			return nil, fmt.Errorf("node ids: %s: the entry for %q holds no node id", path, k.URL)
		}
	}
	return list, nil
}

// saveNodes writes nodes.json in one step.
func saveNodes(path string, list []knownNode) error {
	body, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return fmt.Errorf("node ids: %w", err)
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(body, '\n'), 0o600); err != nil {
		return fmt.Errorf("node ids: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("node ids: %w", err)
	}
	return nil
}

// directEntry is the index of base's entry in list, -1 when there is none.
func directEntry(list []knownNode, base *url.URL) int {
	for i, k := range list {
		if k.Via == viaDirect && k.URL == base.String() {
			return i
		}
	}
	return -1
}

// recordNode records id as the node at base: pairing decides which node a
// URL is.
func recordNode(path string, base *url.URL, id string) error {
	list, err := loadNodes(path)
	if err != nil {
		return err
	}
	if i := directEntry(list, base); i >= 0 {
		list[i].ID = id
	} else {
		list = append(list, knownNode{URL: base.String(), ID: id, Via: viaDirect})
	}
	return saveNodes(path, list)
}

// recordRelayNode records n, as its pairing link named it, replacing an
// earlier entry for the same node.
func recordRelayNode(path string, n client.RelayNode) error {
	list, err := loadNodes(path)
	if err != nil {
		return err
	}
	entry := knownNode{URL: "https://" + n.Relay, ID: n.ID, Via: viaRelay, Key: identity.EncodePublic(n.Key), Name: n.Name}
	for i, k := range list {
		if k.Via == viaRelay && k.ID == n.ID {
			list[i] = entry
			return saveNodes(path, list)
		}
	}
	return saveNodes(path, append(list, entry))
}

// relayNode finds the node with id ("" for any) recorded through the relay
// at host ("" for any): there must be exactly one.
func relayNode(path, host, id string) (client.RelayNode, error) {
	list, err := loadNodes(path)
	if err != nil {
		return client.RelayNode{}, err
	}
	var found []knownNode
	for _, k := range list {
		if k.Via == viaRelay && (id == "" || k.ID == id) && (host == "" || k.URL == "https://"+host) {
			found = append(found, k)
		}
	}
	where := "through a relay"
	if host != "" {
		where = "through https://" + host
	}
	switch {
	case len(found) == 0 && id != "":
		return client.RelayNode{}, fmt.Errorf("this computer has not paired with %s %s: run tether pair on the node's computer, then tether pair --link - here with the link it shows", id, where)
	case len(found) == 0:
		return client.RelayNode{}, fmt.Errorf("this computer has not paired with any node %s: run tether pair on the node's computer, then tether pair --link - here with the link it shows", where)
	case len(found) > 1:
		var ids []string
		for _, k := range found {
			ids = append(ids, k.ID)
		}
		return client.RelayNode{}, fmt.Errorf("several nodes are paired %s: pick one with --node-id (%s)", where, strings.Join(ids, ", "))
	}
	k := found[0]
	relayHost, err := client.ParseRelayURL(k.URL)
	if err != nil {
		return client.RelayNode{}, fmt.Errorf("node ids: the entry for %s: %w", k.ID, err)
	}
	key, err := identity.DecodePublic(k.Key)
	if err != nil || identity.DeviceID(key) != k.ID {
		return client.RelayNode{}, fmt.Errorf("node ids: the entry for %s holds no key of that node: pair with it again with tether pair --link -", k.ID)
	}
	return client.RelayNode{Relay: relayHost, ID: k.ID, Key: key, Name: k.Name}, nil
}

// pinNode checks the id the node at base named itself with against the one
// recorded for base; without one, it records this id.
func pinNode(path string, base *url.URL, id string) error {
	list, err := loadNodes(path)
	if err != nil {
		return err
	}
	i := directEntry(list, base)
	switch {
	case i < 0:
		return saveNodes(path, append(list, knownNode{URL: base.String(), ID: id, Via: viaDirect}))
	case list[i].ID != id:
		return fmt.Errorf("the node at %s names itself %s, but this computer paired with %s there, so nothing was sent; "+
			"if tether was set up again on that computer, pair with it again: tether pair --node %s --code CODE", base, id, list[i].ID, base)
	}
	return nil
}
