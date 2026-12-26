package setup

import (
	"bytes"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestConfirmIgnoresBufferedYes(t *testing.T) {
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pr.Close()
		pw.Close()
	})
	if _, err := pw.Write([]byte("y\n")); err != nil {
		t.Fatal(err)
	}
	shown := make(chan struct{}, 1)
	w := &signalWriter{shown: shown, needle: "install the service?"}
	p := &Prompter{In: pr, Out: w, Term: func(io.Reader) bool { return true }}
	type ans struct {
		ok  bool
		err error
	}
	done := make(chan ans, 1)
	go func() {
		ok, err := p.Confirm("install the service?")
		done <- ans{ok, err}
	}()
	select {
	case <-shown:
	case <-time.After(2 * time.Second):
		t.Fatal("question was not shown")
	}
	if _, err := pw.Write([]byte("n\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-done:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.ok {
			t.Fatal("buffered y confirmed the question")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("confirm did not finish")
	}
}

type signalWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	shown  chan struct{}
	needle string
	sent   bool
}

func (w *signalWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n, err := w.buf.Write(p)
	if !w.sent && strings.Contains(w.buf.String(), w.needle) {
		w.sent = true
		w.shown <- struct{}{}
	}
	return n, err
}
