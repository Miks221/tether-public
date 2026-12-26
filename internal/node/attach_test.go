package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Miks221/tether-public/internal/dsh"
	"github.com/Miks221/tether-public/internal/kiro/kirotest"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

func testPicture(t *testing.T, format string, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.RGBA{200, 10, 10, 255})
	var b bytes.Buffer
	var err error
	switch format {
	case "png":
		err = png.Encode(&b, img)
	case "jpeg":
		err = jpeg.Encode(&b, img, nil)
	case "gif":
		err = gif.Encode(&b, img, nil)
	}
	if err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// testWebP is the header of a lossless WebP of w×h, padded: enough for its
// canvas, which is all the node reads.
func testWebP(w, h int) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WEBPVP8L\x00\x00\x00\x00\x2f")
	bits := make([]byte, 4)
	binary.LittleEndian.PutUint32(bits, uint32(w-1)|uint32(h-1)<<14)
	return append(append(b, bits...), make([]byte, 40)...)
}

func attachArgs(m map[string]any) json.RawMessage {
	raw, _ := json.Marshal(m)
	return raw
}

// attachUpload uploads data as caller, in chunks, and returns the
// attachment id.
func attachUpload(t *testing.T, n *Node, c Caller, host, conv, ext, mime string, data []byte) (string, error) {
	t.Helper()
	ctx := context.Background()
	sum := sha256.Sum256(data)
	res, err := n.Do(ctx, c, "conversation.attach", attachArgs(map[string]any{"host": host, "conversation": conv, "name_ext": ext, "mime": mime, "size": len(data), "sha256": hex.EncodeToString(sum[:])}))
	if err != nil {
		return "", err
	}
	opened := res.(map[string]any)
	if opened["chunk"] != attachMaxChunk || opened["max_bytes"] != attachMaxSize {
		t.Fatalf("open answer %v", opened)
	}
	id := opened["upload_id"].(string)
	var last any
	for off := 0; off < len(data); off += attachMaxChunk {
		end := min(off+attachMaxChunk, len(data))
		if last, err = n.Do(ctx, c, "conversation.attach", attachArgs(map[string]any{"upload_id": id, "offset": off, "data": data[off:end]})); err != nil {
			return "", err
		}
	}
	got, _ := last.(map[string]any)["attachment_id"].(string)
	if got != id {
		t.Fatalf("last chunk answer %v", last)
	}
	return id, nil
}

// A picture comes in in chunks and lands under the state directory by host
// and conversation, 0700 and 0600, with its size from its header; a store
// opened again keeps it; the log has no file name or path.
func TestAttachUploadStoresPictures(t *testing.T) {
	n, logs := newTestNode(t)
	big := append(testPicture(t, "png", 3, 2), bytes.Repeat([]byte{0}, 1200<<10)...) // three chunks
	for _, tc := range []struct {
		ext, mime string
		data      []byte
		w, h      int
	}{
		{"png", "image/png", big, 3, 2},
		{".JPG", "image/jpeg", testPicture(t, "jpeg", 5, 4), 5, 4},
		{"gif", "image/gif", testPicture(t, "gif", 2, 7), 2, 7},
		{"webp", "image/webp", testWebP(640, 480), 640, 480},
	} {
		id, err := attachUpload(t, n, Caller{}, hostCursor, "c-1", tc.ext, tc.mime, tc.data)
		if err != nil {
			t.Fatalf("%s: %v", tc.ext, err)
		}
		files, err := n.att.take("local", hostCursor, []string{id})
		if err != nil || len(files) != 1 || files[0].Width != tc.w || files[0].Height != tc.h || files[0].Mime != tc.mime {
			t.Fatalf("%s: %+v %v", tc.ext, files, err)
		}
		want := filepath.Join(n.cfg.UploadsDir(), hostCursor, "c-1", id+"."+strings.ToLower(strings.TrimPrefix(tc.ext, ".")))
		if files[0].Path != want {
			t.Fatalf("path %s, want %s", files[0].Path, want)
		}
		raw, _ := os.ReadFile(want)
		if !bytes.Equal(raw, tc.data) {
			t.Fatalf("%s: stored bytes differ", tc.ext)
		}
		if runtime.GOOS != "windows" {
			for p, mode := range map[string]os.FileMode{want: 0o600, filepath.Dir(want): 0o700, filepath.Dir(filepath.Dir(want)): 0o700, n.cfg.UploadsDir(): 0o700} {
				if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != mode {
					t.Fatalf("%s mode %v %v", p, fi.Mode().Perm(), err)
				}
			}
		}
	}
	newID, err := attachUpload(t, n, Caller{}, hostCodex, "", "png", "image/png", testPicture(t, "png", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(n.cfg.UploadsDir(), hostCodex, "new", newID+".png")); err != nil {
		t.Fatalf("a picture for a new conversation goes under new: %v", err)
	}
	again, err := newAttachStore(n.cfg.UploadsDir(), time.Now)
	if err != nil || len(again.all) != 5 {
		t.Fatalf("reopened: %d %v", len(again.all), err)
	}
	if files, err := again.take("local", hostCodex, []string{newID}); err != nil || len(files) != 1 || files[0].Width != 1 {
		t.Fatalf("reopened take: %+v %v", files, err)
	}
	if strings.Contains(logs.String(), n.cfg.UploadsDir()) || strings.Contains(logs.String(), ".png") || !strings.Contains(logs.String(), "picture uploaded") {
		t.Fatalf("log: %s", logs.String())
	}
	st, err := call(t, n, "cursor.status", `{}`)
	if err != nil {
		t.Fatal(err)
	}
	a := st.(CursorStatus).Attach
	if a == nil || a.MaxBytes != 200<<20 || a.Chunk != 512<<10 || !a.Hosts[hostCodex] || a.Hosts[hostAntigravity] || a.Hosts[hostKiro] || a.Hosts[hostDSH] {
		t.Fatalf("cursor.status attach %+v", a)
	}
}

func TestAttachRefusals(t *testing.T) {
	n, _ := newTestNode(t)
	ctx := context.Background()
	pic := testPicture(t, "png", 2, 2)
	sum := sha256.Sum256(pic)
	good := map[string]any{"host": hostCursor, "conversation": "c-1", "name_ext": "png", "mime": "image/png", "size": len(pic), "sha256": hex.EncodeToString(sum[:])}
	with := func(k string, v any) json.RawMessage {
		m := map[string]any{}
		for kk, vv := range good {
			m[kk] = vv
		}
		m[k] = v
		return attachArgs(m)
	}
	for _, bad := range []json.RawMessage{
		with("host", "vscode"),
		with("conversation", "../escape"),
		with("conversation", "a/b"),
		with("conversation", ".hidden"),
		with("name_ext", "heic"),
		with("name_ext", "svg"),
		with("mime", "image/jpeg"),
		with("size", 0),
		with("size", 200<<20+1),
		with("sha256", "xyz"),
	} {
		if _, err := n.Do(ctx, Caller{}, "conversation.attach", bad); code(err) != protocol.CodeBadRequest {
			t.Fatalf("%s: %v", bad, err)
		}
	}
	// 200 MB is still taken
	if _, err := n.Do(ctx, Caller{}, "conversation.attach", with("size", 200<<20)); err != nil {
		t.Fatalf("200 MB: %v", err)
	}
	open := func(c Caller, args json.RawMessage) string {
		t.Helper()
		res, err := n.Do(ctx, c, "conversation.attach", args)
		if err != nil {
			t.Fatal(err)
		}
		return res.(map[string]any)["upload_id"].(string)
	}
	chunk := func(c Caller, id string, off int, data []byte) error {
		_, err := n.Do(ctx, c, "conversation.attach", attachArgs(map[string]any{"upload_id": id, "offset": off, "data": data}))
		return err
	}
	phoneA, phoneB := Caller{Remote: true, Device: "dev-a"}, Caller{Remote: true, Device: "dev-b"}

	id := open(phoneA, attachArgs(good))
	if err := chunk(phoneB, id, 0, pic); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such upload") {
		t.Fatalf("another device's upload: %v", err)
	}
	if _, err := n.Do(ctx, phoneB, "conversation.attach", attachArgs(map[string]any{"upload_id": id, "cancel": true})); code(err) != protocol.CodeBadRequest {
		t.Fatalf("another device cancels: %v", err)
	}
	if err := chunk(phoneA, id, 5, pic[:5]); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "starts at 0") {
		t.Fatalf("out of order: %v", err)
	}
	if err := chunk(phoneA, id, 0, make([]byte, attachMaxChunk+1)); code(err) != protocol.CodeBadRequest {
		t.Fatalf("oversized chunk: %v", err)
	}
	if err := chunk(phoneA, id, 0, pic); err != nil {
		t.Fatal(err)
	}
	if _, err := n.att.take("d:dev-b", hostCursor, []string{id}); code(err) != protocol.CodeBadRequest {
		t.Fatalf("another device sends it: %v", err)
	}
	if _, err := n.att.take("d:dev-a", hostCodex, []string{id}); code(err) != protocol.CodeBadRequest {
		t.Fatalf("another host: %v", err)
	}
	if files, err := n.att.take("d:dev-a", hostCursor, []string{id}); err != nil || len(files) != 1 {
		t.Fatalf("its own: %v", err)
	}
	if _, err := n.att.take("d:dev-a", hostCursor, []string{id, id}); code(err) != protocol.CodeBadRequest {
		t.Fatalf("twice in one send: %v", err)
	}

	// the hash or the first bytes not matching drop the upload
	wrongSum := open(phoneA, with("sha256", strings.Repeat("0", 64)))
	if err := chunk(phoneA, wrongSum, 0, pic); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("hash: %v", err)
	}
	jpg := testPicture(t, "jpeg", 2, 2)
	jsum := sha256.Sum256(jpg)
	disguised := open(phoneA, attachArgs(map[string]any{"host": hostCursor, "name_ext": "png", "mime": "image/png", "size": len(jpg), "sha256": hex.EncodeToString(jsum[:])}))
	if err := chunk(phoneA, disguised, 0, jpg); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "picture type") {
		t.Fatalf("a JPEG named png: %v", err)
	}
	tiny := []byte("\x89PNG\r\n\x1a\n") // a PNG signature and nothing to tell its size
	tsum := sha256.Sum256(tiny)
	short := open(phoneA, attachArgs(map[string]any{"host": hostCursor, "name_ext": "png", "mime": "image/png", "size": len(tiny), "sha256": hex.EncodeToString(tsum[:])}))
	if err := chunk(phoneA, short, 0, tiny); code(err) != protocol.CodeBadRequest {
		t.Fatalf("a picture without a header: %v", err)
	}
	for _, gone := range []string{wrongSum, disguised, short} {
		if err := chunk(phoneA, gone, 0, pic); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "no such upload") {
			t.Fatalf("a dropped upload goes on: %v", err)
		}
	}

	// at most four in progress per device; another device still may
	n.att.mu.Lock()
	for _, a := range n.att.all {
		if !a.done {
			n.att.dropLocked(a)
		}
	}
	n.att.mu.Unlock()
	for i := 0; i < attachMaxOpen; i++ {
		open(phoneA, attachArgs(good))
	}
	if _, err := n.Do(ctx, phoneA, "conversation.attach", attachArgs(good)); code(err) != protocol.CodeUnavailable {
		t.Fatalf("a fifth upload: %v", err)
	}
	open(phoneB, attachArgs(good))
	// a share guest never reaches the action
	if _, err := n.Do(ctx, Caller{Remote: true, Device: "guest", Share: "s1"}, "conversation.attach", attachArgs(good)); code(err) != protocol.CodeUnauthorized {
		t.Fatalf("a guest uploads: %v", err)
	}
}

// Idle uploads go after ten minutes, pictures after seven days, the oldest
// first past the total; whatever no entry names is cleared when the store
// opens; no path leaves the uploads directory.
func TestAttachExpiryAndCap(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "uploads")
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now }
	s, err := newAttachStore(dir, clock)
	if err != nil {
		t.Fatal(err)
	}
	pic := testPicture(t, "png", 1, 1)
	sum := sha256.Sum256(pic)
	open := func(conv string) *attachment {
		t.Helper()
		a, err := s.open("local", attachOpen{Host: hostKiro, Conv: conv, Ext: "png", Mime: "image/png", Size: int64(len(pic)), SHA256: hex.EncodeToString(sum[:])})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}
	idle := open("k1")
	done := open("k1")
	if _, ok, _, err := s.chunk("local", done.ID, 0, pic); err != nil || !ok {
		t.Fatalf("finish: %v", err)
	}
	now = now.Add(attachIdle)
	if k := s.sweep(false); k != 1 || s.all[idle.ID] != nil || s.all[done.ID] == nil {
		t.Fatalf("idle sweep dropped %d", k)
	}
	if _, err := os.Stat(s.pathOf(idle, true)); !os.IsNotExist(err) {
		t.Fatalf("the idle part stays: %v", err)
	}
	now = now.Add(attachKeep)
	if k := s.sweep(false); k != 0 {
		t.Fatal("the idle sweep must leave finished pictures")
	}
	if k := s.sweep(true); k != 1 || len(s.all) != 0 {
		t.Fatalf("keep sweep dropped %d, left %d", k, len(s.all))
	}
	if _, err := os.Stat(filepath.Join(dir, hostKiro)); !os.IsNotExist(err) {
		t.Fatalf("an emptied directory stays: %v", err)
	}

	// past the total the oldest finished pictures make room
	s.mu.Lock()
	for i, at := range []int64{3, 1, 2} {
		id := strings.Repeat(string(rune('a'+i)), 32)
		s.all[id] = &attachment{ID: id, Owner: "local", Host: hostCursor, Ext: "png", Mime: "image/png", Size: attachTotal / 3, At: at, done: true}
	}
	s.mu.Unlock()
	open("k2")
	s.mu.Lock()
	left := []string{}
	for id, a := range s.all {
		if a.done {
			left = append(left, id)
		}
	}
	s.mu.Unlock()
	slices.Sort(left)
	if !slices.Equal(left, []string{strings.Repeat("a", 32), strings.Repeat("c", 32)}) {
		t.Fatalf("left %v, want the oldest (b) gone", left)
	}
	s.mu.Lock()
	for id := range s.all {
		if s.all[id].done {
			delete(s.all, id)
		}
	}
	for i := 0; i < attachMaxOpen-1; i++ {
		s.all[strings.Repeat("e", 31)+string(rune('0'+i))] = &attachment{ID: "x", Owner: "other", Host: hostCursor, Ext: "png", Size: attachTotal / 3}
	}
	s.mu.Unlock()
	if _, err := s.open("local", attachOpen{Host: hostKiro, Ext: "png", Mime: "image/png", Size: attachMaxSize, SHA256: hex.EncodeToString(sum[:])}); code(err) != protocol.CodeUnavailable {
		t.Fatalf("uploads in progress fill the total: %v", err)
	}

	// what no entry names is removed at the next start, a part included
	stray := filepath.Join(dir, hostCodex, "c9", strings.Repeat("f", 32)+".png")
	if err := os.MkdirAll(filepath.Dir(stray), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stray, pic, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "index.json"), []byte(`[{"id":"../../x","owner":"local","host":"codex","ext":"png","size":1}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := newAttachStore(dir, clock)
	if err != nil || len(again.all) != 0 {
		t.Fatalf("reopened: %v %v", again.all, err)
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Fatalf("a stray file stays: %v", err)
	}

	for _, host := range []string{hostCursor, hostCodex, hostKiro, hostDSH, hostAntigravity} {
		for _, conv := range []string{"", "c-1", strings.Repeat("z", 128)} {
			p := again.pathOf(&attachment{ID: strings.Repeat("0", 32), Host: host, Conv: conv, Ext: "webp"}, true)
			if rel, err := filepath.Rel(dir, p); err != nil || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
				t.Fatalf("%s escapes %s", p, dir)
			}
		}
	}
}

// A Cursor send with pictures goes through the agent window's submit with
// their paths and sizes; a window whose script does not say it carries
// pictures gets nothing. A queued message keeps its pictures by id; one whose
// picture is gone fails with attachment_gone.
func TestCursorSendCarriesPictures(t *testing.T) {
	n := startBridgeNode(t)
	follow := "queue"
	fb := glassBridge(t, n, func(op string, _ json.RawMessage) (any, string) {
		switch op {
		case "follow":
			return map[string]any{"mode": follow}, ""
		case "submit":
			return map[string]any{"sent": true}, ""
		}
		return map[string]bool{"done": true}, ""
	})
	front := BridgeState{Active: "c-front", InputReady: true, Focused: true, Glass: true, GlassReady: true}
	id, err := attachUpload(t, n, Caller{}, hostCursor, "c-target", "png", "image/png", testPicture(t, "png", 4, 3))
	if err != nil {
		t.Fatal(err)
	}
	args := func(extra string) string {
		return `{"id":"c-target","text":"look","attachments":["` + id + `"]` + extra + `}`
	}

	if _, err := call(t, n, "conversation.send", args("")); code(err) != protocol.CodeUnsupported {
		t.Fatalf("a script that does not carry pictures: %v", err)
	}
	for _, op := range fb.opList() {
		if strings.HasPrefix(op, "submit ") || strings.HasPrefix(op, "send ") {
			t.Fatalf("something was sent: %v", fb.opList())
		}
	}
	withPics := front
	withPics.Images = true
	fb.send(withPics)
	waitFor(t, time.Second, func() bool { return n.br.list()[0].snapshot().Images })
	if r := send(t, n, args("")); !r.Sent {
		t.Fatalf("send %+v", r)
	}
	var sub struct {
		Conversation string        `json:"conversation"`
		Text         string        `json:"text"`
		Images       []bridgeImage `json:"images"`
	}
	for _, op := range fb.opList() {
		if raw, ok := strings.CutPrefix(op, "submit "); ok {
			_ = json.Unmarshal([]byte(raw), &sub)
		}
	}
	files, _ := n.att.take("local", hostCursor, []string{id})
	if sub.Conversation != "c-target" || sub.Text != "look" || len(sub.Images) != 1 || sub.Images[0] != (bridgeImage{Path: files[0].Path, Width: 4, Height: 3}) {
		t.Fatalf("submit %+v", sub)
	}
	if _, err := call(t, n, "conversation.send", `{"id":"c-target","text":"x","attachments":["`+strings.Repeat("0", 32)+`"]}`); code(err) != protocol.CodeBadRequest {
		t.Fatalf("an unknown attachment: %v", err)
	}
	if _, err := n.Do(context.Background(), Caller{Remote: true, Device: "dev-b"}, "conversation.send", json.RawMessage(args(""))); code(err) != protocol.CodeBadRequest {
		t.Fatalf("another device's picture: %v", err)
	}
	nine := make([]string, queue.MaxAttachments+1)
	for i := range nine {
		nine[i] = strings.Repeat("1", 31) + string(rune('0'+i))
	}
	tooMany, _ := json.Marshal(map[string]any{"id": "c-target", "text": "x", "attachments": nine})
	if _, err := call(t, n, "conversation.send", string(tooMany)); code(err) != protocol.CodeBadRequest {
		t.Fatalf("nine pictures: %v", err)
	}

	running := []RunningConv{{Conversation: "c-target"}}
	busy := withPics
	busy.Running = &running
	fb.send(busy)
	waitFor(t, time.Second, func() bool { return n.Generating("c-target") })
	q := send(t, n, args(""))
	if !q.Queued || n.Queue.Len("c-target") != 1 || !slices.Equal(n.Queue.List("c-target")[0].Attachments, []string{id}) {
		t.Fatalf("queued %+v %+v", q, n.Queue.List("c-target"))
	}
	if err := os.Remove(files[0].Path); err != nil {
		t.Fatal(err)
	}
	ev := n.Hub.Subscribe(16)
	ev.Watch("c-target", true)
	if _, err := call(t, n, "conversation.send", `{"id":"c-target","item_id":"`+q.ItemID+`","now":true}`); code(err) != protocol.CodeBadRequest || !strings.Contains(err.Error(), "gone") {
		t.Fatalf("send now with a gone picture: %v", err)
	}
	if n.Queue.Len("c-target") != 0 {
		t.Fatalf("the item stays: %+v", n.Queue.List("c-target"))
	}
	deadline := time.After(time.Second)
	for {
		select {
		case e := <-ev.Events():
			if strings.Contains(string(e.Data), `"reason":"attachment_gone"`) && strings.Contains(string(e.Data), q.ItemID) {
				return
			}
		case <-deadline:
			t.Fatal("no queue event with attachment_gone")
		}
	}
}

// A Codex send with pictures starts its turn with them as local files.
func TestCodexSendCarriesPictures(t *testing.T) {
	n := newCodexNode(t, codexTestHome(t))
	app := &fakeCodexIPC{}
	fakeCodexDesktop(t, app)
	id, err := attachUpload(t, n, Caller{}, hostCodex, codexIdle, "jpg", "image/jpeg", testPicture(t, "jpeg", 2, 2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "next", "attachments": []string{id}}); err != nil {
		t.Fatal(err)
	}
	want := []string{"owner " + codexIdle, "turn " + codexIdle + " next pictures=1", "picture .jpg"}
	if calls := app.took(); !slices.Equal(calls, want) {
		t.Fatalf("calls %q, want %q", calls, want)
	}
	other, err := attachUpload(t, n, Caller{}, hostCursor, "", "png", "image/png", testPicture(t, "png", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	_, err = doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "next", "attachments": []string{other}})
	wantCode(t, err, protocol.CodeBadRequest, "no such attachment")
	if calls := app.took(); len(calls) != 0 {
		t.Fatalf("a Cursor picture reached Codex: %q", calls)
	}
}

// Queued Codex messages keep their pictures by id: one whose picture is
// gone by its turn fails with attachment_gone and the next goes on, with
// its picture.
func TestCodexQueueDeliversPicturesOrDropsTheGone(t *testing.T) {
	home := codexTestHome(t)
	f := useFakeCodexIPC(t)
	n, logs := newQueueNode(t, codexQueueConfig(t, home))
	events := watchQueue(t, n, codexIdle)
	n.codexTick(context.Background())
	gone, err := attachUpload(t, n, Caller{}, hostCodex, codexIdle, "png", "image/png", testPicture(t, "png", 1, 1))
	if err != nil {
		t.Fatal(err)
	}
	kept, err := attachUpload(t, n, Caller{}, hostCodex, codexIdle, "webp", "image/webp", testWebP(8, 8))
	if err != nil {
		t.Fatal(err)
	}
	head, _, err := n.Queue.EnqueueAttached(hostCodex, codexIdle, "with-a-gone-picture", "local", "", "", "", nil, []string{gone}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	files, _ := n.att.take("local", hostCodex, []string{gone})
	if err := os.Remove(files[0].Path); err != nil {
		t.Fatal(err)
	}
	res, err := doCodex(t, n, "codex.conversation.send", map[string]any{"id": codexIdle, "text": "with-a-picture", "attachments": []string{kept}})
	wantQueued(t, res, err, 2)
	waitFor(t, 2*time.Second, func() bool { return slices.Equal(f.started(), []string{"with-a-picture"}) })
	waitFor(t, time.Second, func() bool {
		return events.has(map[string]string{"action": "failed", "reason": "attachment_gone", "item_id": head.ID, "via": "codex-ipc"})
	})
	var pics []int
	f.set(func(f *queueCodexIPC) { pics = slices.Clone(f.pictures) })
	if !slices.Equal(pics, []int{1}) || n.Queue.Len(codexIdle) != 0 {
		t.Fatalf("pictures %v queue %v", pics, texts(n.Queue.List(codexIdle)))
	}
	if strings.Contains(logs.String(), n.cfg.UploadsDir()) {
		t.Fatal("a picture's path is in the log")
	}
}

// A Kiro send with pictures puts them in the prompt as ACP image blocks when
// the window's agent says it takes them, and is refused when it does not.
func TestKiroSendCarriesPictures(t *testing.T) {
	for _, takes := range []bool{true, false} {
		ws := t.TempDir()
		n, logs := startKiroNode(t, kiroTestHome(t, ws))
		srv := kirotest.Start(t, kiroToken)
		srv.Images = takes
		dialKiroBridge(t, n, []string{ws}, srv.Endpoint(1, ws))
		kiroWait(t, "the window connected", func() bool { return kiroConnected(n) == 1 })
		pic := testPicture(t, "png", 3, 3)
		id, err := attachUpload(t, n, Caller{}, hostKiro, kiroSess, "png", "image/png", pic)
		if err != nil {
			t.Fatal(err)
		}
		st, _ := call(t, n, "cursor.status", `{}`)
		if st.(CursorStatus).Attach.Hosts[hostKiro] != takes {
			t.Fatalf("status says kiro takes pictures %v, want %v", st.(CursorStatus).Attach.Hosts[hostKiro], takes)
		}
		_, err = doCodex(t, n, "kiro.conversation.send", map[string]any{"id": kiroSess, "text": "see this", "attachments": []string{id}})
		if !takes {
			wantCode(t, err, protocol.CodeUnsupported, "pictures")
			for _, c := range srv.Calls() {
				if c.Method == "session/prompt" {
					t.Fatal("a prompt went out")
				}
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var p struct {
			Prompt []map[string]string `json:"prompt"`
		}
		_ = json.Unmarshal(srv.WaitCall(t, "session/prompt").Params, &p)
		if len(p.Prompt) != 2 || p.Prompt[0]["text"] != "see this" || p.Prompt[1]["type"] != "image" || p.Prompt[1]["mimeType"] != "image/png" ||
			p.Prompt[1]["data"] != base64.StdEncoding.EncodeToString(pic) {
			t.Fatalf("prompt %v", p.Prompt)
		}
		if strings.Contains(logs.String(), base64.StdEncoding.EncodeToString(pic)) {
			t.Fatal("the picture is in the log")
		}
	}
}

// A DSH send with pictures hands the bridge their bytes and types; a bridge
// that does not say it carries them gets nothing.
func TestDSHSendCarriesPictures(t *testing.T) {
	for _, takes := range []bool{true, false} {
		n, _ := startDSHNode(t, false)
		extra := map[string]any{}
		if takes {
			extra["images"] = true
		}
		b := dialDSHSaying(t, n, dsh.BridgeProtocol, extra)
		waitFor(t, 2*time.Second, func() bool { return n.dshBridge() != nil })
		gif := testPicture(t, "gif", 2, 2)
		id, err := attachUpload(t, n, Caller{}, hostDSH, dshSess, "gif", "image/gif", gif)
		if err != nil {
			t.Fatal(err)
		}
		_, err = doCodex(t, n, "dsh.conversation.send", map[string]any{"id": dshSess, "text": "this", "attachments": []string{id}})
		if !takes {
			wantCode(t, err, protocol.CodeUnsupported, "pictures")
			if strings.Contains(b.opsJoined(), "send ") {
				t.Fatalf("something was sent: %s", b.opsJoined())
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		var req struct {
			Text   string              `json:"text"`
			Images []map[string]string `json:"images"`
		}
		for _, op := range strings.Split(b.opsJoined(), "\n") {
			if raw, ok := strings.CutPrefix(op, "send "); ok {
				_ = json.Unmarshal([]byte(raw), &req)
			}
		}
		if req.Text != "this" || len(req.Images) != 1 || req.Images[0]["media_type"] != "image/gif" || req.Images[0]["data"] != base64.StdEncoding.EncodeToString(gif) {
			t.Fatalf("send %+v", req)
		}
	}
}

// Antigravity takes no pictures from tether: its sends refuse them.
func TestAntigravityRefusesPictures(t *testing.T) {
	n, _ := newTestNode(t)
	for _, action := range []string{"antigravity.conversation.send", "antigravity.conversation.new"} {
		if _, err := call(t, n, action, `{"id":"`+strings.Repeat("a", 36)+`","text":"x","prompt":"x","attachments":["`+strings.Repeat("0", 32)+`"]}`); code(err) != protocol.CodeUnsupported {
			t.Fatalf("%s: %v", action, err)
		}
	}
}
