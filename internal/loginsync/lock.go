package loginsync

import (
	"context"
	"os"
	"path/filepath"
	"time"
)

func lockJournal(ctx context.Context, p string) (func(), error) {
	if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
		return nil, errStore
	}
	if st, err := os.Lstat(p); err == nil && !st.Mode().IsRegular() {
		return nil, errStore
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, errStore
	}
	for {
		ok, err := tryLock(f)
		if err != nil {
			f.Close()
			return nil, errStore
		}
		if ok {
			return func() { unlock(f); f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, errStore
		case <-time.After(25 * time.Millisecond):
		}
	}
}
