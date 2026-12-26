package antigravity

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protowire"

	_ "modernc.org/sqlite"
)

type offlineRow struct {
	id, title, uris, parent string
	last                    int64
	depth                   int
}

func openOfflineDB(t *testing.T, path string, rows []offlineRow) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT, title TEXT, last_modified_time INTEGER,
		workspace_uris TEXT, parent_conversation_id TEXT, nesting_depth INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := sqlDB.Exec(`INSERT INTO conversation_summaries VALUES (?,?,?,?,?,?)`,
			r.id, r.title, r.last, r.uris, r.parent, r.depth); err != nil {
			t.Fatal(err)
		}
	}
}

func TestOfflineDSNWindowsPath(t *testing.T) {
	dsn := offlineDSN(`C:\Users\x\conversation_summaries.db`)
	if !strings.HasPrefix(dsn, "file:") {
		t.Fatalf("not a file URI: %s", dsn)
	}
	if !strings.Contains(dsn, "mode=ro") {
		t.Fatalf("missing mode=ro: %s", dsn)
	}
	if strings.Contains(dsn, "immutable") {
		t.Fatalf("immutable: %s", dsn)
	}
	if strings.Contains(dsn, `\`) {
		t.Fatalf("raw backslash: %s", dsn)
	}
}

func TestConversationDSNImmutable(t *testing.T) {
	dsn := conversationDSN(`C:\Users\x\conversations\cascade01.db`)
	if !strings.HasPrefix(dsn, "file:") || !strings.Contains(dsn, "mode=ro") || !strings.Contains(dsn, "immutable=1") {
		t.Fatalf("conversation dsn: %s", dsn)
	}
	if strings.Contains(dsn, `\`) {
		t.Fatalf("raw backslash: %s", dsn)
	}
}

func TestOfflineStepsDecodesPayload(t *testing.T) {
	dir := t.TempDir()
	id := "cascade01"
	path := filepath.Join(dir, "conversations", id+".db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	secret := "thinking secret stdout secret stack line raw text that must not show"
	ts := pbMsg(1, pbVarint(1, 1_700_000_000))
	user := pbMsg(pfUser, append(pbString(1, "from the query"), pbMsg(3, pbString(1, "from the item"))...))
	planner := pbMsg(pfPlanner, append(append(pbString(1, "draft"), pbString(3, "thinking secret")...), pbString(8, "final")...))
	planArg := append(pbString(1, "steps"), pbString(2, "huge plan body")...)
	planRender := pbMsg(9, pbString(1, "Updated the plan"))
	plan := pbMsg(pfGeneric, append(pbMsg(1, planArg), pbMsg(2, pbMsg(3, planRender))...))
	hiddenRender := append(pbVarint(4, 1), pbString(1, "hidden title")...)
	hidden := pbMsg(pfGeneric, pbMsg(2, pbMsg(3, hiddenRender)))
	details := append(pbString(1, "shown to the user"), pbString(3, "stack line")...)
	errMsg := pbMsg(pfError, pbMsg(3, details))
	run := pbMsg(pfRun, append(pbString(23, "go test"), pbString(4, "stdout secret")...))
	badUTF := pbMsg(pfUser, pbBytes(1, []byte{0xff, 0xfe}))
	rows := []stepFixture{
		{0, 14, 3, ts, user, 0},
		{1, 15, 3, nil, planner, 0},
		{2, 132, 3, nil, plan, 0},
		{3, 132, 3, nil, hidden, 0},
		{4, 17, 7, nil, errMsg, 0},
		{5, 21, 3, nil, run, 0},
		{6, 14, 3, nil, []byte{0x0a}, 0},
		{7, 14, 3, nil, []byte(secret), 1},
		{8, 14, 3, nil, badUTF, 0},
	}
	writeStepDB(t, path, rows)
	before := dirNames(t, filepath.Dir(path))
	steps, base, err := OfflineSteps(dir, id)
	if err != nil {
		t.Fatal(err)
	}
	after := dirNames(t, filepath.Dir(path))
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Fatalf("conversation dir changed: %v -> %v", before, after)
	}
	if base != 0 || len(steps) != 9 {
		t.Fatalf("base %d steps %d", base, len(steps))
	}
	bubbles := Rows(steps)
	var texts []string
	for _, b := range bubbles {
		texts = append(texts, b.Role+":"+b.Text)
		if b.Tool != nil {
			texts[len(texts)-1] = b.Role + ":" + b.Tool.Name + ":" + b.Tool.Summary
		}
		if strings.Contains(b.Text, "secret") || strings.Contains(b.Text, "stack") || (b.Tool != nil && strings.Contains(b.Tool.Summary, "secret")) {
			t.Fatalf("row showed a field that is not a summary: role %s", b.Role)
		}
	}
	want := []string{
		"user:from the item",
		"assistant:final",
		"tool:plan:Updated the plan",
		"assistant:shown to the user",
		"tool:run_command:go test",
		"user:",
		"user:",
		"user:",
	}
	if strings.Join(texts, "\n") != strings.Join(want, "\n") {
		t.Fatalf("rows:\n%s", strings.Join(texts, "\n"))
	}
	if bubbles[0].CreatedAt != time.Unix(1_700_000_000, 0).UnixMilli() || bubbles[0].RowID != 1 {
		t.Fatalf("user row %+v", bubbles[0])
	}
	if bubbles[3].RowID != 5 || bubbles[4].Tool.Status != "completed" {
		t.Fatalf("later rows %+v %+v", bubbles[3], bubbles[4])
	}
	if bubbles[2].Tool.Status != "completed" {
		t.Fatalf("plan status %s", bubbles[2].Tool.Status)
	}
}

func TestOfflineStepsReadFallsBackOnlyForItsFile(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := OfflineSteps(dir, "../escape"); err == nil {
		t.Fatal("path escaped")
	}
	id := "cascade01"
	path := filepath.Join(dir, "conversations", id+".db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "conversations", "cascade02.db")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OfflineSteps(dir, "cascade02"); err == nil {
		t.Fatal("symlink opened")
	}
}

type stepFixture struct {
	idx, typ, status int
	meta, payload    []byte
	format           int
}

func writeStepDB(t *testing.T, path string, rows []stepFixture) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	if _, err := sqlDB.Exec(`CREATE TABLE steps (
		idx INTEGER PRIMARY KEY,
		step_type INTEGER,
		status INTEGER,
		has_subtrajectory INTEGER,
		metadata BLOB,
		error_details BLOB,
		permissions BLOB,
		task_details BLOB,
		render_info BLOB,
		step_payload BLOB,
		step_format INTEGER)`); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := sqlDB.Exec(`INSERT INTO steps (idx, step_type, status, metadata, step_payload, step_format) VALUES (?,?,?,?,?,?)`,
			r.idx, r.typ, r.status, r.meta, r.payload, r.format); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := sqlDB.Exec(`PRAGMA journal_mode=WAL`); err != nil {
		t.Fatal(err)
	}
	if _, err := sqlDB.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		t.Fatal(err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return names
}

func pbString(num protowire.Number, s string) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendString(b, s)
}

func pbBytes(num protowire.Number, raw []byte) []byte {
	b := protowire.AppendTag(nil, num, protowire.BytesType)
	return protowire.AppendBytes(b, raw)
}

func pbVarint(num protowire.Number, v uint64) []byte {
	b := protowire.AppendTag(nil, num, protowire.VarintType)
	return protowire.AppendVarint(b, v)
}

func pbMsg(num protowire.Number, msg []byte) []byte {
	return pbBytes(num, msg)
}

func TestOfflineCorpusCounts(t *testing.T) {
	if os.Getenv("TETHER_AG_CORPUS") == "" {
		t.Skip()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".gemini", "antigravity", "conversations")
	before := dirNames(t, dir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".db") {
			continue
		}
		id := strings.TrimSuffix(name, ".db")
		if !ValidID(id) {
			continue
		}
		files++
		path := filepath.Join(dir, name)
		stepsN, bad := corpusPayloads(t, path)
		steps, _, err := OfflineSteps(filepath.Dir(dir), id)
		if err != nil {
			t.Fatalf("%s open", id[:8])
		}
		rows := Rows(steps)
		user, asst, tool := 0, 0, 0
		for _, b := range rows {
			switch b.Role {
			case "user":
				user++
			case "assistant":
				asst++
			case "tool":
				tool++
			}
		}
		t.Logf("%s steps %d rows %d user %d assistant %d tool %d bad %d", id[:8], stepsN, len(rows), user, asst, tool, bad)
		if bad != 0 {
			t.Errorf("%s bad %d", id[:8], bad)
		}
		if len(steps) != stepsN && stepsN <= maxOfflineSteps {
			t.Errorf("%s decoded %d want %d", id[:8], len(steps), stepsN)
		}
	}
	after := dirNames(t, dir)
	if strings.Join(before, ",") != strings.Join(after, ",") {
		t.Fatalf("conversations dir changed: %d -> %d names", len(before), len(after))
	}
	if files == 0 {
		t.Fatal("no conversation files")
	}
}

func corpusPayloads(t *testing.T, path string) (int, int) {
	t.Helper()
	sqlDB, err := sql.Open("sqlite", conversationDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer sqlDB.Close()
	rows, err := sqlDB.Query(`SELECT step_payload, step_format FROM steps`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n, bad := 0, 0
	for rows.Next() {
		var payload []byte
		var format sql.NullInt64
		if err := rows.Scan(&payload, &format); err != nil {
			t.Fatal(err)
		}
		n++
		if format.Valid && format.Int64 == 0 && !stepPayloadOK(payload) {
			bad++
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return n, bad
}
