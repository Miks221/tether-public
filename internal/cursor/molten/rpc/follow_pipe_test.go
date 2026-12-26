package rpc

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"
)

func TestFollowAllowlistClosesTheRequestWriter(t *testing.T) {
	before := runtime.NumGoroutine()
	_, _, err := followPost(context.Background(), []byte("frame"), func(context.Context, io.Reader) (*http.Response, error) {
		return nil, errors.New("path outside the allowlist")
	})
	if err == nil {
		t.Fatal("post error was dropped")
	}
	deadline := time.Now().Add(time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := runtime.NumGoroutine(); got > before {
		t.Fatalf("request writer still running: %d -> %d", before, got)
	}
}
