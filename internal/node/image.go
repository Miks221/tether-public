package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

// conversation.image hands a page the bytes of a picture a Cursor message
// shows the way Cursor does, ![alt](path): only a path written so in that
// very message (its id and rowid name it), only an image by both its name
// and its first bytes, at most imageMaxSize, read in chunks. A request with
// length 0 asks for the size and type alone. The log has the conversation
// and the byte count, never the path.

const (
	imageMaxSize  = 25 << 20
	imageMaxChunk = 512 << 10
	imageMaxPath  = 4096
)

var imageExts = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// imageRefs matches what web/app/markdown.js shows as a picture.
var imageRefs = regexp.MustCompile(`!\[([^\[\]\n]*)\]\(<?([^\s()<>\[\]]+)>?\)`)

type imageAnswer struct {
	Size   int64  `json:"size"`
	Mime   string `json:"mime"`
	MTime  int64  `json:"mtime"` // unix ms: a file changed between chunks is refused
	Offset int64  `json:"offset"`
	Data   []byte `json:"data,omitempty"` // base64 in JSON
}

func (n *Node) readImage(ctx context.Context, _ Caller, args json.RawMessage) (any, error) {
	var a struct {
		ID     string `json:"id"`
		RowID  int64  `json:"rowid"`
		Path   string `json:"path"`
		Offset int64  `json:"offset"`
		Length int    `json:"length"`
	}
	if err := decodeArgs(args, &a); err != nil {
		return nil, err
	}
	switch {
	case a.ID == "" || a.RowID <= 0 || a.Path == "" || len(a.Path) > imageMaxPath:
		return nil, protocol.NewError(protocol.CodeBadRequest, "id, rowid and path required")
	case a.Offset < 0 || a.Length < 0 || a.Length > imageMaxChunk:
		return nil, protocol.NewError(protocol.CodeBadRequest, "bad offset or length")
	}
	bubbles, err := n.imageMessage(ctx, a.ID, a.RowID)
	if err != nil {
		return nil, err
	}
	var text string
	found := false
	for _, b := range bubbles {
		// only a reply: a device that may send could otherwise cite any picture on the disk itself
		if b.RowID == a.RowID && b.Role == "assistant" {
			text, found = b.Text, true
			break
		}
	}
	if !found || !imageCited(text, a.Path) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such picture in that message")
	}
	file, err := imageFile(a.Path, n.Workspace(a.ID))
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "picture unavailable")
	}
	out, err := readImageChunk(file, a.Offset, a.Length)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "picture unavailable")
	}
	n.log.Info("conversation image", "conversation", a.ID, "offset", a.Offset, "bytes", len(out.Data), "size", out.Size)
	return out, nil
}

// imageMessage reads the line at rowid from where conversation.read reads
// the conversation: a Molten conversation's rowids are its session's, not
// the old library's.
func (n *Node) imageMessage(ctx context.Context, id string, rowid int64) ([]db.Bubble, error) {
	opt := db.ReadOptions{AfterRowID: rowid - 1, Limit: 1}
	_, viaMolten, err := n.readsMolten(id)
	if err != nil {
		return nil, err
	}
	if viaMolten {
		page, err := n.readMolten(ctx, id, opt)
		if err != nil {
			return nil, err
		}
		return page.Bubbles, nil
	}
	h, err := n.history()
	if err != nil {
		return nil, err
	}
	page, err := h.Read(ctx, id, opt)
	if errors.Is(err, db.ErrBadID) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "invalid conversation id")
	}
	if err != nil {
		n.log.Warn("history read failed", "err", err.Error())
		return nil, protocol.NewError(protocol.CodeUnavailable, "conversation history unavailable")
	}
	return page.Bubbles, nil
}

// imageCited reports whether text shows path as a picture.
func imageCited(text, path string) bool {
	for _, m := range imageRefs.FindAllStringSubmatch(text, 256) {
		if m[2] == path {
			return true
		}
	}
	return false
}

// imageFile turns what a message wrote into a file path: an absolute path,
// a file:// URL, or a path relative to the conversation's workspace.
func imageFile(ref, workspace string) (string, error) {
	p := ref
	if strings.HasPrefix(p, "file://") {
		u, err := url.Parse(p)
		if err != nil || (u.Host != "" && u.Host != "localhost") {
			return "", errors.New("not a local file")
		}
		p = u.Path
		if runtime.GOOS == "windows" {
			p = strings.TrimPrefix(p, "/")
		}
	} else if strings.Contains(p, "://") || strings.HasPrefix(p, "data:") {
		return "", errors.New("not a local file")
	}
	p = filepath.FromSlash(p)
	if !filepath.IsAbs(p) {
		if workspace == "" {
			return "", errors.New("relative path without a workspace")
		}
		p = filepath.Join(workspace, p)
	}
	p = filepath.Clean(p)
	if _, ok := imageExts[strings.ToLower(filepath.Ext(p))]; !ok {
		return "", errors.New("not a picture")
	}
	return p, nil
}

func readImageChunk(path string, offset int64, length int) (imageAnswer, error) {
	f, err := os.Open(path)
	if err != nil {
		return imageAnswer{}, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return imageAnswer{}, err
	}
	if !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > imageMaxSize {
		return imageAnswer{}, errors.New("not a picture file")
	}
	head := make([]byte, 16)
	if _, err := io.ReadFull(f, head); err != nil {
		return imageAnswer{}, err
	}
	mime := sniffImage(head)
	if mime == "" || mime != imageExts[strings.ToLower(filepath.Ext(path))] {
		return imageAnswer{}, errors.New("contents are not that picture type")
	}
	out := imageAnswer{Size: st.Size(), Mime: mime, MTime: st.ModTime().UnixMilli(), Offset: offset}
	if length == 0 || offset >= st.Size() {
		return out, nil
	}
	buf := make([]byte, min(int64(length), st.Size()-offset))
	k, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return imageAnswer{}, err
	}
	out.Data = buf[:k]
	return out, nil
}

func sniffImage(h []byte) string {
	switch {
	case bytes.HasPrefix(h, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(h, []byte{0xFF, 0xD8, 0xFF}):
		return "image/jpeg"
	case bytes.HasPrefix(h, []byte("GIF87a")), bytes.HasPrefix(h, []byte("GIF89a")):
		return "image/gif"
	case len(h) >= 12 && bytes.Equal(h[:4], []byte("RIFF")) && bytes.Equal(h[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}
