package node

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/Miks221/tether-public/internal/codex"
	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/protocol"
)

type previewRequest struct {
	Host           string `json:"host"`
	ID             string `json:"id"`
	RowID          int64  `json:"rowid"`
	Path           string `json:"path"`
	Offset         int64  `json:"offset"`
	Length         int    `json:"length"`
	ThumbnailAbove int64  `json:"thumbnail_above"`
}

func (n *Node) previewMessage(ctx context.Context, caller Caller, args json.RawMessage, request *previewRequest) (string, string, error) {
	if err := decodeArgs(args, request); err != nil {
		return "", "", err
	}
	if request.Host == "" {
		request.Host = hostCursor
	}
	if request.Host != hostCursor && request.Host != hostCodex {
		return "", "", protocol.NewError(protocol.CodeBadRequest, "unknown preview host")
	}
	if caller.Share != "" || caller.Remote && !n.deviceHas(caller.Device, convReadAction[request.Host]) {
		return "", "", protocol.NewError(protocol.CodeUnauthorized, "conversation read permission required")
	}
	if request.ID == "" || request.RowID <= 0 || request.Path == "" || len(request.Path) > imageMaxPath ||
		request.Offset < 0 || request.Length < 0 || request.Length > imageMaxChunk {
		return "", "", protocol.NewError(protocol.CodeBadRequest, "invalid file request")
	}
	var bubbles []db.Bubble
	var workspace string
	if request.Host == hostCodex {
		reader, err := n.codexReader()
		if err != nil {
			return "", "", err
		}
		thread, err := reader.Thread(ctx, request.ID)
		if err != nil {
			return "", "", n.codexThreadError("codex preview", err)
		}
		page, err := reader.Read(ctx, request.ID, db.ReadOptions{BeforeRowID: request.RowID + 1, Limit: 1})
		if err != nil {
			return "", "", n.codexThreadError("codex preview", err)
		}
		bubbles, workspace = page.Bubbles, codex.PlainPath(thread.Cwd)
	} else {
		var err error
		bubbles, err = n.imageMessage(ctx, request.ID, request.RowID)
		if err != nil {
			return "", "", err
		}
		workspace = n.Workspace(request.ID)
	}
	for _, bubble := range bubbles {
		if bubble.RowID == request.RowID && bubble.Role == "assistant" {
			return bubble.Text, workspace, nil
		}
	}
	return "", "", protocol.NewError(protocol.CodeBadRequest, "no such reply")
}

func openPreviewFile(path, workspace string) (*os.File, error) {
	roots := []string{workspace}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		roots = append(roots, filepath.Join(home, "Downloads"))
	}
	for _, dir := range roots {
		if !localAbs(dir) || filepath.Dir(dir) == dir {
			continue
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil || !filepath.IsLocal(rel) || strings.Contains(rel, ":") || strings.Contains("/"+filepath.ToSlash(rel), "/.") {
			continue
		}
		root, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		defer root.Close()
		info, err := root.Lstat(rel)
		if err != nil || !info.Mode().IsRegular() {
			break
		}
		return root.Open(rel)
	}
	return nil, errors.New("file outside preview scope")
}

var previewRefs = regexp.MustCompile(`\[[^\[\]\n]+\]\(<?([^\s()<>\[\]]+)>?\)`)
var htmlStart = regexp.MustCompile(`(?is)^(?:<!--.*?-->\s*)*(?:<!doctype\s+html\b|<html\b|<head\b|<body\b|<meta\b|<style\b|<div\b|<main\b)`)

func (n *Node) readPreview(ctx context.Context, caller Caller, args json.RawMessage) (any, error) {
	var request previewRequest
	text, workspace, err := n.previewMessage(ctx, caller, args, &request)
	if err != nil {
		return nil, err
	}
	cited := false
	for _, match := range previewRefs.FindAllStringSubmatchIndex(text, 256) {
		if (match[0] == 0 || text[match[0]-1] != '!') && text[match[2]:match[3]] == request.Path {
			cited = true
			break
		}
	}
	if !cited {
		return nil, protocol.NewError(protocol.CodeBadRequest, "no such link in that reply")
	}
	unavailable := protocol.NewError(protocol.CodeUnavailable, "HTML preview unavailable")
	path, err := localMessageFile(request.Path, workspace)
	ext := strings.ToLower(filepath.Ext(path))
	if err != nil || ext != ".html" && ext != ".htm" {
		return nil, unavailable
	}
	file, err := openPreviewFile(path, workspace)
	if err != nil {
		return nil, unavailable
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > imageMaxSize {
		return nil, unavailable
	}
	head, err := io.ReadAll(io.LimitReader(file, 1024))
	if err != nil || !htmlStart.Match(bytes.TrimSpace(bytes.TrimPrefix(head, []byte("\xef\xbb\xbf")))) {
		return nil, unavailable
	}
	chunk, err := readFileChunk(file, info, "text/html", request.Offset, request.Length)
	if err != nil {
		return nil, unavailable
	}
	return chunk, nil
}
