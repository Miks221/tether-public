package moltendb

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Miks221/tether-public/internal/cursor/db"
	"github.com/Miks221/tether-public/internal/cursor/transcript"
)

// ReadTranscript reads the daemon's transcript of a session, the fallback
// when its store cannot be read: a preview, marked Partial. The file is
//
//	<root>/projects/<project>/agent-transcripts/<id>/<id>.jsonl
//
// looked up level by level with Lstat: a link at any level is not followed,
// and the file is opened without following one.
func (r *Reader) ReadTranscript(ctx context.Context, id string, opt db.ReadOptions) (Page, error) {
	if !validID(id) {
		return Page{}, ErrBadID
	}
	projects := filepath.Join(r.root, "projects")
	if !lstatDir(r.root) || !lstatDir(projects) {
		return Page{}, ErrNotFound
	}
	names, err := r.listDir(projects)
	if err != nil {
		return Page{}, ErrNotFound
	}
	for _, name := range names {
		dir := filepath.Join(projects, name, "agent-transcripts", id)
		dirs, ok := lstatDirs(r.root, projects, filepath.Join(projects, name), filepath.Dir(dir), dir)
		if !ok {
			continue
		}
		path := filepath.Join(dir, id+".jsonl")
		fi, ok := lstatFile(path, r.lim.transcript)
		if !ok {
			continue
		}
		f, err := r.openFile(path, fi)
		if err != nil {
			continue
		}
		if !unchanged(dirs) {
			f.Close()
			continue
		}
		preview, err := transcript.ReadFile(ctx, f)
		f.Close()
		if err != nil {
			if ctx.Err() != nil {
				return Page{}, ctx.Err()
			}
			return Page{}, fmt.Errorf("moltendb: transcript: %w", err)
		}
		if preview.Found {
			return previewPage(preview, opt), nil
		}
	}
	return Page{}, ErrNotFound
}

// listDir is the sorted names in dir (a directory, not a link), at most
// lim.projects of them.
func (r *Reader) listDir(dir string) ([]string, error) {
	di, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(dir)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !os.SameFile(di, fi) {
		return nil, errNoRoot
	}
	names, err := f.Readdirnames(r.lim.projects)
	if err != nil && len(names) == 0 {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// previewPage turns a transcript preview into read-only lines numbered from 1.
// A user line's context is left out (attached files would come with it),
// and so is its text from an <attached_files> block left unclosed on.
func previewPage(p transcript.Preview, opt db.ReadOptions) Page {
	var lines []db.Bubble
	for i, l := range p.Lines {
		row := int64(i + 1)
		if opt.AfterRowID > 0 && row <= opt.AfterRowID || opt.BeforeRowID > 0 && row >= opt.BeforeRowID {
			continue
		}
		text, cut := l.Text, false
		if j := strings.Index(text, "<attached_files>"); j >= 0 {
			text, cut = strings.TrimSpace(text[:j]), true
		}
		b := db.Bubble{ID: fmt.Sprintf("t%d", row), RowID: row, Role: l.Role, Answers: l.Answers}
		b.Text, b.Truncated = clip(text, db.MaxBubbleText)
		b.Truncated = b.Truncated || cut
		lines = append(lines, b)
	}
	if limit := clamp(opt.Limit); len(lines) > limit {
		if opt.AfterRowID > 0 {
			lines = lines[:limit]
		} else {
			lines = lines[len(lines)-limit:]
		}
	}
	page := Page{Page: db.Page{Bubbles: nonNil(lines), NextAfterRowID: opt.AfterRowID}, Partial: true, Truncated: p.Cut}
	if n := len(lines); n > 0 {
		page.NextBeforeRowID = lines[0].RowID
		if opt.BeforeRowID == 0 {
			page.NextAfterRowID = lines[n-1].RowID
		}
	}
	return page
}
