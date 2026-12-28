package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/jpeg"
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

const (
	imageMaxSize  = 25 << 20
	imageMaxChunk = 512 << 10
	imageMaxPath  = 4096
)

var imageExts = map[string]string{".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".gif": "image/gif", ".webp": "image/webp"}

// imageRefs matches what web/app/markdown.js shows as a picture.
var imageRefs = regexp.MustCompile(`!\[([^\[\]\n]*)\]\(<?([^\s()<>\[\]]+)>?\)`)

type imageAnswer struct {
	Thumbnail []byte `json:"thumbnail,omitempty"`
	Size      int64  `json:"size"`
	Mime      string `json:"mime"`
	MTime     int64  `json:"mtime"` // unix ms: a file changed between chunks is refused
	Offset    int64  `json:"offset"`
	Data      []byte `json:"data,omitempty"` // base64 in JSON
}

func (n *Node) readImage(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var request previewRequest
	text, workspace, err := n.previewMessage(ctx, caller, args, &request)
	if err != nil {
		return nil, err
	}
	if !imageCited(text, request.Path) {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such picture in that message")
	}
	file, err := imageFile(request.Path, workspace)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "picture unavailable")
	}
	var handle *os.File
	if request.Host == hostCodex {
		handle, err = openPreviewFile(file, workspace)
	} else {
		handle, err = os.Open(file)
	}
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "picture unavailable")
	}
	defer handle.Close()
	out, err := readImageChunk(handle, file, request.Offset, request.Length)
	if err != nil {
		return nil, protocol.NewError(protocol.CodeUnavailable, "picture unavailable")
	}
	if request.ThumbnailAbove > 0 && out.Size > request.ThumbnailAbove && request.Length == 0 && request.Offset == 0 && request.Host == hostCodex {
		out.Thumbnail = imagePreview(ctx, handle, out)
	}
	n.log.Info("conversation image", "conversation", request.ID, "offset", request.Offset, "bytes", len(out.Data), "size", out.Size)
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

func localMessageFile(ref, workspace string) (string, error) {
	p := ref
	if strings.HasPrefix(p, "//") || strings.HasPrefix(p, `\\`) {
		return "", errors.New("not a local file")
	}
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
	} else if decoded, err := url.PathUnescape(p); err == nil {
		p = decoded
	}
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, p[2:])
	}
	p = filepath.FromSlash(p)
	if strings.HasPrefix(p, "//") || strings.HasPrefix(p, `\\`) {
		return "", errors.New("not a local file")
	}
	if !filepath.IsAbs(p) {
		if workspace == "" {
			return "", errors.New("relative path without a workspace")
		}
		p = filepath.Join(workspace, p)
	}
	return filepath.Clean(p), nil
}

func imageFile(ref, workspace string) (string, error) {
	p, err := localMessageFile(ref, workspace)
	if err != nil {
		return "", err
	}
	if _, ok := imageExts[strings.ToLower(filepath.Ext(p))]; !ok {
		return "", errors.New("not a picture")
	}
	return p, nil
}

func readImageChunk(f *os.File, path string, offset int64, length int) (imageAnswer, error) {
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
	return readFileChunk(f, st, mime, offset, length)
}

func readFileChunk(f *os.File, st os.FileInfo, mime string, offset int64, length int) (imageAnswer, error) {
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

var thumbnailSlot = make(chan struct{}, 1)

func imagePreview(ctx context.Context, file *os.File, meta imageAnswer) []byte {
	if meta.Mime == "image/webp" || meta.Size > 12<<20 {
		return nil
	}
	select {
	case thumbnailSlot <- struct{}{}:
		defer func() { <-thumbnailSlot }()
	case <-ctx.Done():
		return nil
	}
	raw, err := io.ReadAll(io.NewSectionReader(file, 0, meta.Size))
	if err != nil {
		return nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(raw))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > (12<<20)/cfg.Height {
		return nil
	}
	source, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	longest := max(cfg.Width, cfg.Height, 720)
	width, height := max(1, cfg.Width*720/longest), max(1, cfg.Height*720/longest)
	small := image.NewRGBA(image.Rect(0, 0, width, height))
	for row := range height {
		for col := range width {
			small.Set(col, row, source.At(col*cfg.Width/width, row*cfg.Height/height))
		}
	}
	var result bytes.Buffer
	if jpeg.Encode(&result, small, &jpeg.Options{Quality: 78}) != nil || result.Len() > 256<<10 {
		return nil
	}
	return result.Bytes()
}
