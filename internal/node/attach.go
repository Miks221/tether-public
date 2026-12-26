package node

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"hash"
	"image"
	_ "image/gif"  // DecodeConfig of an uploaded GIF
	_ "image/jpeg" // and JPEG
	_ "image/png"  // and PNG; WebP has no decoder in the standard library (webpSize)
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/fsutil"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/queue"
)

// conversation.attach takes a picture from a device in chunks, for a send
// or a new conversation of one host that this same device makes later
// (attachments: [id…]). The first call opens an upload ({host,
// conversation?, name_ext, mime, size, sha256}); each later one ({upload_id,
// offset, data}) appends the next chunk in order, and the last checks size,
// SHA-256 and that the first bytes are the picture type the name says.
// Files live under <state>/uploads/<host>/<conversation or new>/<id>.<ext>
// (directories 0700, files 0600); index.json there names the finished ones
// and who uploaded them. An upload without a chunk for attachIdle is
// dropped; a finished picture stays attachKeep, and past attachTotal the
// oldest go first. The log has host, conversation, upload id, byte counts
// and type, never a file name or a path.

const (
	attachMaxSize   = 200 << 20 // one picture
	attachMaxChunk  = 512 << 10
	attachMaxOpen   = 4 // uploads in progress per device
	attachIdle      = 10 * time.Minute
	attachKeep      = 7 * 24 * time.Hour
	attachTotal     = 2 << 30
	attachIdleEvery = time.Minute
	attachKeepEvery = time.Hour
)

var (
	attachIDPattern   = regexp.MustCompile(`^[0-9a-f]{32}$`)
	attachConvPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	attachSHAPattern  = regexp.MustCompile(`^[0-9a-f]{64}$`)
	attachHostNames   = map[string]bool{hostCursor: true, hostCodex: true, hostKiro: true, hostDSH: true, hostAntigravity: true}

	// errAttachmentGone: a picture a queued message names was cleared away
	// before it went out.
	errAttachmentGone = errors.New("an attached picture is gone")
	// errAttachUnsupported: the host, or the window or bridge that would
	// deliver, cannot take pictures; nothing was sent.
	errAttachUnsupported = errors.New("this app cannot take pictures from tether")
)

// attachment is one upload; a finished one is in index.json.
type attachment struct {
	ID     string `json:"id"`
	Owner  string `json:"owner"`
	Host   string `json:"host"`
	Conv   string `json:"conversation,omitempty"`
	Ext    string `json:"ext"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	At     int64  `json:"at"` // unix ms it finished

	done    bool
	written int64
	sum     hash.Hash
	touched time.Time
}

// attachFile is a finished picture as a send path takes it.
type attachFile struct {
	ID     string
	Path   string
	Mime   string
	Size   int64
	Width  int
	Height int
}

type attachStore struct {
	mu  sync.Mutex
	dir string
	now func() time.Time
	all map[string]*attachment
}

func attachOwner(c Caller) string {
	if c.Remote {
		return "d:" + c.Device
	}
	return "local"
}

// newAttachStore opens dir, keeps the finished pictures index.json names
// whose files are still there, and removes everything else in it (a part
// of an upload, a file no entry names).
func newAttachStore(dir string, now func() time.Time) (*attachStore, error) {
	s := &attachStore{dir: dir, now: now, all: map[string]*attachment{}}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if raw, err := os.ReadFile(s.indexPath()); err == nil {
		var list []*attachment
		if json.Unmarshal(raw, &list) == nil {
			for _, a := range list {
				if a == nil || !attachIDPattern.MatchString(a.ID) || !attachHostNames[a.Host] || (a.Conv != "" && !attachConvPattern.MatchString(a.Conv)) || imageExts["."+a.Ext] == "" || a.Owner == "" {
					continue
				}
				fi, err := os.Lstat(s.pathOf(a, false))
				if err != nil || !fi.Mode().IsRegular() || fi.Size() != a.Size {
					continue
				}
				a.done = true
				s.all[a.ID] = a
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.prune()
	_ = s.saveLocked()
	return s, nil
}

func (s *attachStore) indexPath() string { return filepath.Join(s.dir, "index.json") }

// pathOf is where a's file is; part is the file while it is uploading.
// Every element was checked against a fixed pattern or table, so it stays
// under dir.
func (s *attachStore) pathOf(a *attachment, part bool) string {
	conv := a.Conv
	if conv == "" {
		conv = "new"
	}
	name := a.ID + "." + a.Ext
	if part {
		name += ".part"
	}
	return filepath.Join(s.dir, a.Host, conv, name)
}

// prune removes every file and directory under dir that no upload owns.
// Caller holds s.mu.
func (s *attachStore) prune() {
	keep := map[string]bool{s.indexPath(): true}
	for _, a := range s.all {
		keep[s.pathOf(a, !a.done)] = true
	}
	var dirs []string
	_ = filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == s.dir {
			return nil
		}
		if d.IsDir() {
			dirs = append(dirs, p)
			return nil
		}
		if !keep[p] {
			_ = os.Remove(p)
		}
		return nil
	})
	// deepest first: an emptied directory goes, one that holds a picture stays
	sort.Slice(dirs, func(i, j int) bool { return len(dirs[i]) > len(dirs[j]) })
	for _, d := range dirs {
		_ = os.Remove(d)
	}
}

func (s *attachStore) saveLocked() error {
	list := []*attachment{}
	for _, a := range s.all {
		if a.done {
			list = append(list, a)
		}
	}
	sort.Slice(list, func(i, j int) bool {
		return list[i].At < list[j].At || list[i].At == list[j].At && list[i].ID < list[j].ID
	})
	raw, err := json.Marshal(list)
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(s.indexPath(), raw, 0o600)
}

// dropLocked removes a and its file.
func (s *attachStore) dropLocked(a *attachment) {
	_ = os.Remove(s.pathOf(a, !a.done))
	delete(s.all, a.ID)
}

// sweep drops uploads idle past attachIdle and, with keep, finished
// pictures older than attachKeep. It returns how many went.
func (s *attachStore) sweep(keep bool) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	gone, saved := 0, false
	for _, a := range s.all {
		switch {
		case !a.done && now.Sub(a.touched) >= attachIdle:
			s.dropLocked(a)
			gone++
		case keep && a.done && now.Sub(time.UnixMilli(a.At)) >= attachKeep:
			s.dropLocked(a)
			gone, saved = gone+1, true
		}
	}
	if keep {
		s.prune()
	}
	if saved {
		_ = s.saveLocked()
	}
	return gone
}

// roomLocked makes room for size more bytes within attachTotal, the oldest
// finished pictures first; false when the uploads in progress alone leave
// none.
func (s *attachStore) roomLocked(size int64) bool {
	var used int64
	var done []*attachment
	for _, a := range s.all {
		used += a.Size
		if a.done {
			done = append(done, a)
		}
	}
	sort.Slice(done, func(i, j int) bool { return done[i].At < done[j].At })
	dropped := false
	for len(done) > 0 && used+size > attachTotal {
		used -= done[0].Size
		s.dropLocked(done[0])
		done, dropped = done[1:], true
	}
	if dropped {
		_ = s.saveLocked()
	}
	return used+size <= attachTotal
}

type attachOpen struct {
	Host   string `json:"host"`
	Conv   string `json:"conversation"`
	Ext    string `json:"name_ext"`
	Mime   string `json:"mime"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// open starts an upload for owner.
func (s *attachStore) open(owner string, o attachOpen) (*attachment, error) {
	ext := strings.TrimPrefix(strings.ToLower(o.Ext), ".")
	sum := strings.ToLower(o.SHA256)
	switch {
	case !attachHostNames[o.Host]:
		return nil, protocol.NewError(protocol.CodeBadRequest, "host is cursor, codex, kiro, dsh or antigravity")
	case o.Conv != "" && !attachConvPattern.MatchString(o.Conv):
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	case imageExts["."+ext] == "":
		return nil, protocol.NewError(protocol.CodeBadRequest, "only png, jpg, jpeg, gif and webp pictures")
	case o.Mime != imageExts["."+ext]:
		return nil, protocol.NewError(protocol.CodeBadRequest, "mime does not match the picture type")
	case o.Size <= 0 || o.Size > attachMaxSize:
		return nil, protocol.NewError(protocol.CodeBadRequest, "a picture is at most %d MB", attachMaxSize>>20)
	case !attachSHAPattern.MatchString(sum):
		return nil, protocol.NewError(protocol.CodeBadRequest, "sha256 must be 64 hex digits")
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, protocol.NewError(protocol.CodeInternal, "upload id")
	}
	a := &attachment{ID: hex.EncodeToString(raw), Owner: owner, Host: o.Host, Conv: o.Conv, Ext: ext, Mime: o.Mime, Size: o.Size, SHA256: sum, sum: sha256.New(), touched: s.now()}
	s.mu.Lock()
	defer s.mu.Unlock()
	open := 0
	for _, b := range s.all {
		if !b.done && b.Owner == owner {
			open++
		}
	}
	if open >= attachMaxOpen {
		return nil, protocol.NewError(protocol.CodeUnavailable, "%d uploads from this device are still in progress; wait for one to finish", attachMaxOpen)
	}
	if !s.roomLocked(a.Size) {
		return nil, protocol.NewError(protocol.CodeUnavailable, "the computer's picture uploads are full; try again later")
	}
	p := s.pathOf(a, true)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "uploads unavailable")
	}
	_ = os.Chmod(filepath.Dir(p), 0o700)
	_ = os.Chmod(filepath.Dir(filepath.Dir(p)), 0o700)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "uploads unavailable")
	}
	f.Close()
	s.all[a.ID] = a
	return a, nil
}

// ownedLocked is the upload id of owner; the same error for one that is
// not there and one of another device.
func (s *attachStore) ownedLocked(owner, id string) (*attachment, error) {
	a := s.all[id]
	if a == nil || a.Owner != owner {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such upload")
	}
	return a, nil
}

// chunk appends data at offset to owner's upload id; the last one finishes
// it (finishLocked). done is true once the picture is complete, fresh only
// for the chunk that completed it (a repeated last chunk gets the same
// answer).
func (s *attachStore) chunk(owner, id string, offset int64, data []byte) (a *attachment, done, fresh bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err = s.ownedLocked(owner, id)
	if err != nil {
		return nil, false, false, err
	}
	if a.done {
		return a, true, false, nil
	}
	switch {
	case offset != a.written:
		return nil, false, false, protocol.NewError(protocol.CodeBadRequest, "chunk out of order: the next one starts at %d", a.written)
	case len(data) == 0 || len(data) > attachMaxChunk:
		return nil, false, false, protocol.NewError(protocol.CodeBadRequest, "a chunk is 1 byte to %d KiB", attachMaxChunk>>10)
	case a.written+int64(len(data)) > a.Size:
		s.dropLocked(a)
		return nil, false, false, protocol.NewError(protocol.CodeBadRequest, "more bytes than the size given; upload dropped")
	}
	if a.written == 0 && len(data) >= 16 && sniffImage(data[:16]) != a.Mime {
		s.dropLocked(a)
		return nil, false, false, protocol.NewError(protocol.CodeBadRequest, "contents are not that picture type; upload dropped")
	}
	f, err := os.OpenFile(s.pathOf(a, true), os.O_WRONLY, 0)
	if err == nil {
		_, err = f.WriteAt(data, offset)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		s.dropLocked(a)
		return nil, false, false, protocol.NewError(protocol.CodeUnavailable, "could not store the chunk; upload dropped")
	}
	a.sum.Write(data)
	a.written += int64(len(data))
	a.touched = s.now()
	if a.written < a.Size {
		return a, false, false, nil
	}
	if err := s.finishLocked(a); err != nil {
		s.dropLocked(a)
		return nil, false, false, err
	}
	return a, true, true, nil
}

// finishLocked checks a complete upload and moves it into place.
func (s *attachStore) finishLocked(a *attachment) error {
	if hex.EncodeToString(a.sum.Sum(nil)) != a.SHA256 {
		return protocol.NewError(protocol.CodeBadRequest, "sha256 does not match; upload dropped")
	}
	part := s.pathOf(a, true)
	w, h, err := pictureSize(part, a.Mime)
	if err != nil {
		return protocol.NewError(protocol.CodeBadRequest, "contents are not that picture type; upload dropped")
	}
	if err := os.Rename(part, s.pathOf(a, false)); err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "could not store the picture; upload dropped")
	}
	a.done, a.Width, a.Height, a.At, a.sum = true, w, h, s.now().UnixMilli(), nil
	if err := s.saveLocked(); err != nil {
		return protocol.NewError(protocol.CodeUnavailable, "could not store the picture; upload dropped")
	}
	return nil
}

// cancel drops owner's upload or finished picture id.
func (s *attachStore) cancel(owner, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, err := s.ownedLocked(owner, id)
	if err != nil {
		return err
	}
	done := a.done
	s.dropLocked(a)
	if done {
		_ = s.saveLocked()
	}
	return nil
}

// take is the files of ids for a send to host: finished pictures of host
// that are still there and, unless owner is "", uploaded by owner. A
// missing file is errAttachmentGone; anything else not taken is a bad
// request (the same for an id of another device).
func (s *attachStore) take(owner, host string, ids []string) ([]attachFile, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > queue.MaxAttachments {
		return nil, protocol.NewError(protocol.CodeBadRequest, "at most %d pictures in one message", queue.MaxAttachments)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	seen := map[string]bool{}
	out := make([]attachFile, 0, len(ids))
	for _, id := range ids {
		a := s.all[id]
		if seen[id] || !attachIDPattern.MatchString(id) {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such attachment")
		}
		seen[id] = true
		if a == nil {
			if owner == "" {
				return nil, errAttachmentGone
			}
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such attachment")
		}
		if (owner != "" && a.Owner != owner) || !a.done || a.Host != host {
			return nil, protocol.NewError(protocol.CodeBadRequest, "no such attachment")
		}
		p := s.pathOf(a, false)
		if fi, err := os.Lstat(p); err != nil || !fi.Mode().IsRegular() || fi.Size() != a.Size {
			s.dropLocked(a)
			_ = s.saveLocked()
			return nil, errAttachmentGone
		}
		out = append(out, attachFile{ID: a.ID, Path: p, Mime: a.Mime, Size: a.Size, Width: a.Width, Height: a.Height})
	}
	return out, nil
}

// pictureSize reads the width and height a picture's header gives, without
// decoding the picture; an error when the header is not mime's.
func pictureSize(path, mime string) (int, int, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	head := make([]byte, 30)
	k, _ := io.ReadFull(f, head)
	if k < 16 || sniffImage(head[:16]) != mime {
		return 0, 0, errors.New("not that picture type")
	}
	if mime == "image/webp" {
		return webpSize(head[:k])
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return 0, 0, err
	}
	cfg, format, err := image.DecodeConfig(f)
	if err != nil || "image/"+format != mime || cfg.Width <= 0 || cfg.Height <= 0 {
		return 0, 0, errors.New("not that picture type")
	}
	return cfg.Width, cfg.Height, nil
}

// webpSize reads the canvas of a WebP's first chunk: lossy (VP8), lossless
// (VP8L) or extended (VP8X).
func webpSize(h []byte) (int, int, error) {
	if len(h) < 30 {
		return 0, 0, errors.New("short webp")
	}
	switch string(h[12:16]) {
	case "VP8 ":
		if !bytes.Equal(h[23:26], []byte{0x9d, 0x01, 0x2a}) {
			break
		}
		w, ht := int(binary.LittleEndian.Uint16(h[26:28])&0x3fff), int(binary.LittleEndian.Uint16(h[28:30])&0x3fff)
		if w > 0 && ht > 0 {
			return w, ht, nil
		}
	case "VP8L":
		if h[20] != 0x2f {
			break
		}
		b := binary.LittleEndian.Uint32(h[21:25])
		return int(b&0x3fff) + 1, int((b>>14)&0x3fff) + 1, nil
	case "VP8X":
		w := int(h[24]) | int(h[25])<<8 | int(h[26])<<16
		ht := int(h[27]) | int(h[28])<<8 | int(h[29])<<16
		return w + 1, ht + 1, nil
	}
	return 0, 0, errors.New("not a webp canvas")
}

// ---- the action ----

func (n *Node) registerAttach() {
	n.Handle(string(capability.ConversationAttach), n.conversationAttach)
}

func (n *Node) conversationAttach(_ context.Context, c Caller, args json.RawMessage) (any, error) {
	if n.att == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "uploads unavailable")
	}
	var a struct {
		attachOpen
		UploadID string `json:"upload_id"`
		Offset   int64  `json:"offset"`
		Data     []byte `json:"data"` // base64 in JSON
		Cancel   bool   `json:"cancel,omitempty"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	owner := attachOwner(c)
	if a.UploadID == "" {
		up, err := n.att.open(owner, a.attachOpen)
		if err != nil {
			return nil, err
		}
		n.log.Info("picture upload started", "host", up.Host, "conversation", up.Conv, "upload", up.ID, "bytes", up.Size, "mime", up.Mime)
		return map[string]any{"upload_id": up.ID, "chunk": attachMaxChunk, "max_bytes": attachMaxSize}, nil
	}
	if !attachIDPattern.MatchString(a.UploadID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such upload")
	}
	if a.Cancel {
		if err := n.att.cancel(owner, a.UploadID); err != nil {
			return nil, err
		}
		return map[string]any{"cancelled": true}, nil
	}
	up, done, fresh, err := n.att.chunk(owner, a.UploadID, a.Offset, a.Data)
	if err != nil {
		var pe *protocol.Error
		if errors.As(err, &pe) && strings.HasSuffix(pe.Message, "upload dropped") {
			n.log.Warn("picture upload dropped", "upload", a.UploadID, "offset", a.Offset, "bytes", len(a.Data))
		}
		return nil, err
	}
	if !done {
		return map[string]any{"upload_id": up.ID, "offset": up.written}, nil
	}
	if fresh {
		n.log.Info("picture uploaded", "host", up.Host, "conversation", up.Conv, "upload", up.ID, "bytes", up.Size, "mime", up.Mime)
	}
	return map[string]any{"attachment_id": up.ID, "size": up.Size, "mime": up.Mime, "width": up.Width, "height": up.Height}, nil
}

// watchUploads drops idle uploads every attachIdleEvery and old pictures
// every attachKeepEvery (and once at the start, in newAttachStore).
func (n *Node) watchUploads() {
	defer n.bg.Done()
	idle := time.NewTicker(attachIdleEvery)
	defer idle.Stop()
	keep := time.NewTicker(attachKeepEvery)
	defer keep.Stop()
	for {
		select {
		case <-n.ctx.Done():
			return
		case <-idle.C:
			if k := n.att.sweep(false); k > 0 {
				n.log.Info("idle picture uploads dropped", "count", k)
			}
		case <-keep.C:
			if k := n.att.sweep(true); k > 0 {
				n.log.Info("old pictures cleared", "count", k)
			}
		}
	}
}

// AttachStatus is cursor.status's attach field: the largest picture the
// node takes, the chunk size, and per host whether a send there can carry
// pictures now.
type AttachStatus struct {
	MaxBytes int             `json:"max_bytes"`
	Chunk    int             `json:"chunk"`
	Hosts    map[string]bool `json:"hosts"`
}

func (n *Node) attachStatus() *AttachStatus {
	if n.att == nil {
		return nil
	}
	return &AttachStatus{MaxBytes: attachMaxSize, Chunk: attachMaxChunk, Hosts: map[string]bool{
		hostCursor:      n.cursorTakesPictures(),
		hostCodex:       true,
		hostKiro:        n.kiroTakesPictures(),
		hostDSH:         n.dshTakesPictures(),
		hostAntigravity: false,
	}}
}

// sendPictures is the files of a send's attachments for host, uploaded by
// the caller; none when it names none.
func (n *Node) sendPictures(c Caller, host string, ids []string) ([]attachFile, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if c.Share != "" {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such attachment")
	}
	if n.att == nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "uploads unavailable")
	}
	files, err := n.att.take(attachOwner(c), host, ids)
	if errors.Is(err, errAttachmentGone) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "an attached picture is gone; attach it again")
	}
	return files, err
}

// queuedPictures is the files of a queued item's attachments for host;
// errAttachmentGone when one has been cleared away.
func (n *Node) queuedPictures(host string, it queue.Item) ([]attachFile, error) {
	if len(it.Attachments) == 0 {
		return nil, nil
	}
	if n.att == nil {
		return nil, errAttachmentGone
	}
	files, err := n.att.take("", host, it.Attachments)
	if err != nil && !errors.Is(err, errAttachmentGone) {
		return nil, errAttachmentGone
	}
	return files, err
}

// picturePaths is the paths of files, for hosts that read them themselves.
func picturePaths(files []attachFile) []string {
	if len(files) == 0 {
		return nil
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Path
	}
	return out
}

// pictureIDs is the ids of files, for a queue item.
func pictureIDs(files []attachFile) []string {
	if len(files) == 0 {
		return nil
	}
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.ID
	}
	return out
}

// attachRefused maps a send path's refusal to carry pictures for the client.
func attachRefused(host string) error {
	return protocol.NewError(protocol.CodeUnsupported, "%s cannot take pictures from tether here; nothing was sent", host)
}

// pictureTotal refuses files that together pass limit (hosts that take
// pictures inline).
func pictureTotal(files []attachFile, limit int64) error {
	var total int64
	for _, f := range files {
		total += f.Size
	}
	if total > limit {
		return protocol.NewError(protocol.CodeBadRequest, "pictures too large for this app: at most %d MB in one message; nothing was sent", limit>>20)
	}
	return nil
}

// pictureBytes reads the files of a send, for hosts that take pictures
// inline; limit bounds them together.
func pictureBytes(files []attachFile, limit int64) ([][]byte, error) {
	if err := pictureTotal(files, limit); err != nil {
		return nil, err
	}
	out := make([][]byte, len(files))
	for i, f := range files {
		raw, err := os.ReadFile(f.Path)
		if err != nil || int64(len(raw)) != f.Size {
			return nil, errAttachmentGone
		}
		out[i] = raw
	}
	return out, nil
}
