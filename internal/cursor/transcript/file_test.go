package transcript

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestReadFileReadsAnOpenTranscript(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join(root, "desk", "agent-transcripts", citeID, citeID+".jsonl")
	writeTranscript(t, path, `{"role":"user","message":{"content":[{"type":"text","text":"<timestamp>Mon</timestamp>\n<user_query>问一句</user_query>"}]}}
{"role":"assistant","message":{"content":[{"type":"text","text":"答一句"},{"type":"tool_use","name":"Shell","input":{"command":"rm -rf x"}}]}}
`)
	want, err := Read(context.Background(), root, citeID)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := ReadFile(context.Background(), f)
	if err != nil {
		t.Fatal(err)
	}
	if mustJSON(t, got) != mustJSON(t, want) || !got.Found || len(got.Lines) != 2 || got.Lines[0].Context != "Mon" {
		t.Fatalf("got %s, want %s", mustJSON(t, got), mustJSON(t, want))
	}
}

func TestReadFileRefusesWhatIsNotARegularFile(t *testing.T) {
	d, err := os.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if got, err := ReadFile(context.Background(), d); err != nil || got.Found {
		t.Fatalf("a directory: %+v %v", got, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	path := filepath.Join(t.TempDir(), "x.jsonl")
	writeTranscript(t, path, `{"role":"user","message":{"content":[{"type":"text","text":"q"}]}}`+"\n")
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := ReadFile(ctx, f); err == nil {
		t.Fatal("a cancelled read went on")
	}
}
