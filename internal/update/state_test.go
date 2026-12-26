package update

import (
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// A check's Note that loaded update.json before SetPending must not write
// that snapshot back over pending, and must not drop failed_serial or a
// higher highest_serial.
func TestNoteDoesNotErasePending(t *testing.T) {
	path := filepath.Join(t.TempDir(), "update.json")
	if err := Save(path, State{HighestSerial: 3, FailedSerial: 4}); err != nil {
		t.Fatal(err)
	}
	entered := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32
	writePause = func() {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() { writePause = nil })

	errNote := make(chan error, 1)
	go func() { errNote <- Note(path, 11, "t", "network") }()
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("note did not reach the replace")
	}
	errSet := make(chan error, 1)
	go func() {
		errSet <- SetPending(path, Pending{Serial: 9, FromVersion: "old", At: "t"})
	}()
	select {
	case <-errSet:
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	if err := <-errNote; err != nil {
		t.Fatal(err)
	}
	if err := <-errSet; err != nil {
		t.Fatal(err)
	}
	st, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Pending == nil || st.Pending.Serial != 9 || st.HighestSerial < 11 || st.FailedSerial != 4 {
		t.Fatalf("state %+v", st)
	}
}
