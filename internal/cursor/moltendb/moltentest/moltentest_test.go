package moltentest

import (
	"bytes"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"testing"

	"google.golang.org/protobuf/encoding/protowire"
)

func open(t *testing.T, dir string) *sql.DB {
	t.Helper()
	pool, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pool.Close() })
	return pool
}

func value(t *testing.T, pool *sql.DB, table, key string) []byte {
	t.Helper()
	var v []byte
	if err := pool.QueryRow(`SELECT value FROM `+table+` WHERE key = ?`, key).Scan(&v); err != nil {
		t.Fatalf("%s: %v", key, err)
	}
	return v
}

// fields returns the bytes fields of a protobuf message by number.
func fields(t *testing.T, b []byte) map[protowire.Number][][]byte {
	t.Helper()
	out := map[protowire.Number][][]byte{}
	for len(b) > 0 {
		num, typ, n := protowire.ConsumeTag(b)
		if n < 0 {
			t.Fatalf("tag: %v", protowire.ParseError(n))
		}
		b = b[n:]
		if typ == protowire.BytesType {
			v, n := protowire.ConsumeBytes(b)
			if n < 0 {
				t.Fatal("bytes")
			}
			out[num] = append(out[num], v)
			b = b[n:]
			continue
		}
		n = protowire.ConsumeFieldValue(num, typ, b)
		if n < 0 {
			t.Fatal("value")
		}
		b = b[n:]
	}
	return out
}

func one(t *testing.T, b []byte, num int) []byte {
	t.Helper()
	got := fields(t, b)[protowire.Number(num)]
	if len(got) != 1 {
		t.Fatalf("field %d: %d values", num, len(got))
	}
	return got[0]
}

// TestNativeSample checks a sample against the session store measured on
// Cursor 3.32.25: two key/value tables, the manifest a TEXT JSON record,
// turn keys of 12 digits from 0 holding 32-byte ids of protobuf turn blocks,
// blocks under 64 lowercase hex digits, the root block a 4-byte
// little-endian length and JSON.
func TestNativeSample(t *testing.T) {
	sp := Cursor33225()
	l := sp.Layout
	if err := l.Validate(); err != nil {
		t.Fatal(err)
	}
	if err := Synthetic().Validate(); err != nil {
		t.Fatal(err)
	}
	root := NewRoot(t)
	dir := Write(t, root, Native("s1"))
	var meta map[string]any
	b, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil || json.Unmarshal(b, &meta) != nil {
		t.Fatalf("meta: %v", err)
	}
	if meta["schemaVersion"] != float64(1) || meta["sessionId"] != "s1" || meta["title"] != "Native s1" || meta["createdAtMs"] != float64(1500) ||
		meta["updatedAtMs"] != float64(2000) || meta["isUnread"] != true || meta["isArchived"] != false || meta["origin"] != "host-native" {
		t.Fatalf("meta: %v", meta)
	}
	pool := open(t, dir)
	var tables []string
	rows, err := pool.Query(`SELECT name FROM sqlite_master WHERE type = 'table' ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var n string
		rows.Scan(&n)
		tables = append(tables, n)
	}
	rows.Close()
	if !slices.Equal(tables, []string{"ItemTable", "cursorDiskKV"}) {
		t.Fatalf("tables %v", tables)
	}
	var typ string
	if err := pool.QueryRow(`SELECT typeof(value) FROM ItemTable WHERE key = 'agentHost:sessionManifest'`).Scan(&typ); err != nil || typ != "text" {
		t.Fatalf("manifest stored as %q: %v", typ, err)
	}
	var man struct {
		Version   int            `json:"manifestVersion"`
		Heads     map[string]int `json:"listHeads"`
		Root      string         `json:"latestRootBlobIdHex"`
		Structure string         `json:"latestStructureIdHex"`
	}
	if json.Unmarshal(value(t, pool, "ItemTable", "agentHost:sessionManifest"), &man) != nil || man.Version != 2 ||
		man.Heads["turns"] != 2 || man.Heads["prompt"] != 2 || man.Heads["archives"] != 0 || len(man.Structure) != 64 {
		t.Fatalf("manifest: %+v", man)
	}
	if man.Root != meta["latestRootBlobIdHex"] {
		t.Fatal("meta and manifest name different roots")
	}
	rb := value(t, pool, "cursorDiskKV", "agentKv:blob:"+man.Root)
	n := binary.LittleEndian.Uint32(rb)
	var rootDoc map[string]any
	if json.Unmarshal(rb[4:4+n], &rootDoc) != nil {
		t.Fatal("root block is not a length and JSON")
	}
	for _, k := range []string{"version", "promptPrefix", "summarySlot", "body", "turns", "archives", "structureId"} {
		if _, ok := rootDoc[k]; !ok {
			t.Fatalf("root block has no %s", k)
		}
	}
	for _, k := range []string{"agentHost:owningClientInstanceId", "agentHost:listingProjection"} {
		value(t, pool, "ItemTable", k)
	}

	var keys []string
	rows, err = pool.Query(`SELECT key FROM cursorDiskKV ORDER BY key`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	blobKey := regexp.MustCompile(`^agentKv:blob:[0-9a-f]{64}$`)
	turnKeys := 0
	for _, k := range keys {
		switch {
		case blobKey.MatchString(k):
		case k == "agentHost:turns:000000000000" || k == "agentHost:turns:000000000001":
			turnKeys++
		case k == "agentHost:prompt:000000000000":
		default:
			t.Errorf("key %q", k)
		}
	}
	if turnKeys != 2 {
		t.Fatalf("%d turn keys", turnKeys)
	}

	idx := value(t, pool, "cursorDiskKV", TurnKey(l, 0))
	if len(idx) != 32 {
		t.Fatalf("index value: %d bytes", len(idx))
	}
	turn := value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(idx))
	agent := one(t, turn, 1)
	user := one(t, agent, 1)
	steps := fields(t, agent)[2]
	if len(user) != 32 || len(steps) != 1 || len(steps[0]) != 32 {
		t.Fatalf("user %d steps %d", len(user), len(steps))
	}
	um := value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(user))
	if string(one(t, um, 1)) != "hello there" || string(one(t, um, 2)) != "a1" {
		t.Fatalf("user block: %q", um)
	}
	state := one(t, um, 10)
	if p := value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(state)); !bytes.HasPrefix(p, []byte(`{`)) {
		t.Fatalf("prompt block: %q", p)
	}
	step := value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(steps[0]))
	if string(one(t, one(t, step, 1), 1)) != "hi, what next?" {
		t.Fatalf("step block: %q", step)
	}

	shell := one(t, value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(value(t, pool, "cursorDiskKV", TurnKey(l, 1)))), 2)
	cmd := value(t, pool, "cursorDiskKV", l.BlobPrefix+hex.EncodeToString(one(t, shell, 1)))
	if string(one(t, cmd, 1)) != "ls -la\necho done" {
		t.Fatalf("shell turn: %q", cmd)
	}
}

func TestOtherSamples(t *testing.T) {
	l := Layout()
	root := NewRoot(t)
	Write(t, root, Imported("s2"))
	Write(t, root, Archived("s3"))
	WriteSpec(t, root, Synthetic(), Child("s4", "s1"))
	WriteSpec(t, root, Synthetic(), SideChat("s5"))
	dir := Write(t, root, Undecodable("s6"))
	pool := open(t, dir)
	if v := value(t, pool, l.BlockTable, TurnKey(l, 2)); string(v) != "short" {
		t.Fatalf("bad index: %q", v)
	}
	var n int
	if err := pool.QueryRow(`SELECT count(*) FROM `+l.BlockTable+` WHERE key = ?`, l.BlobPrefix+hex.EncodeToString(value(t, pool, l.BlockTable, TurnKey(l, 3)))).Scan(&n); err != nil || n != 0 {
		t.Fatalf("missing block stored: %d %v", n, err)
	}
	dir = Write(t, root, OverBudget("s7", 3, 1000))
	if err := open(t, dir).QueryRow(`SELECT count(*) FROM ` + l.BlockTable + ` WHERE key LIKE 'agentHost:turns:%'`).Scan(&n); err != nil || n != 3 {
		t.Fatalf("turns: %d %v", n, err)
	}
	dir = Write(t, root, HugeBlob("s8", 1<<20))
	var max int
	if err := open(t, dir).QueryRow(`SELECT max(length(value)) FROM ` + l.BlockTable).Scan(&max); err != nil || max < 1<<20 {
		t.Fatalf("huge block: %d %v", max, err)
	}
	dir = Write(t, root, OversizeMeta("s9", 70<<10))
	if fi, err := os.Stat(filepath.Join(dir, "meta.json")); err != nil || fi.Size() < 70<<10 {
		t.Fatalf("oversize meta: %v", err)
	}
	var m map[string]any
	b, _ := os.ReadFile(filepath.Join(dir, "meta.json"))
	if json.Unmarshal(b, &m) != nil || m[l.Meta.ID] != "s9" {
		t.Fatal("oversize meta is not valid JSON")
	}
	LinkSession(t, root, "s10")
	if fi, err := os.Lstat(filepath.Join(root, "sessions", "s10")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("session link: %v", err)
	}
	LinkMeta(t, root, "s11")
	if fi, err := os.Lstat(filepath.Join(root, "sessions", "s11", "meta.json")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("meta link: %v", err)
	}
	p := WriteTranscript(t, root, "proj", "s12", [2]string{"user", "q"}, [2]string{"assistant", "a"})
	if b, err := os.ReadFile(p); err != nil || bytes.Count(b, []byte("\n")) != 2 {
		t.Fatalf("transcript: %v", err)
	}
}
