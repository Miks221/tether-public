package rpc

import (
	"errors"
	"strconv"
	"testing"
)

func TestScreenAttachRejectsOtherFields(t *testing.T) {
	if err := screenAttach(map[string]string{
		"sessionId": "sess-1", "lastEventId": "41",
	}, "sessionId", "lastEventId"); err != nil {
		t.Fatal(err)
	}
	if err := screenAttach(map[string]string{
		"sessionId": "sess-1",
	}, "sessionId", "lastEventId"); err != nil {
		t.Fatal(err)
	}
	bad := []map[string]string{
		{"sessionId": "sess-1", "lastEventId": "41", "clientInstanceId": "x"},
		{"sessionId": "sess-1", "clientInstanceId": "x"},
		{"sessionId": "sess-1", "turnId": "t"},
		{"sessionId": "sess-1", "backgroundTaskCompletionsOnly": "true"},
		{"sessionId": "sess-1", "eventId": "41"},
		{"sessionId": "sess-1", "lastEventId": "01"},
		{"sessionId": "sess-1", "lastEventId": "-1"},
		{"sessionId": "sess-1", "lastEventId": "18446744073709551616"},
		{"sessionId": "sess-1", "lastEventId": "nope"},
		{"lastEventId": "41"},
	}
	for _, body := range bad {
		if err := screenAttach(body, "sessionId", "lastEventId"); !errors.Is(err, ErrNotAllowed) {
			t.Fatalf("accepted %#v (%v)", body, err)
		}
	}
}

func TestEventCursorMapIsBounded(t *testing.T) {
	c := &Client{}
	c.cfg.Profile.Attach.Event = "eventId"
	for i := 1; i <= maxEventCursors+1; i++ {
		c.noteCursor("s"+strconv.Itoa(i), strconv.Itoa(i))
	}
	if c.lastCursor("s1") != "" {
		t.Fatal("oldest cursor kept")
	}
	newest := strconv.Itoa(maxEventCursors + 1)
	if c.lastCursor("s"+newest) != newest {
		t.Fatal("newest cursor dropped")
	}
	c.noteCursor("s2", "1")
	if c.lastCursor("s2") != "2" {
		t.Fatalf("cursor moved backward %q", c.lastCursor("s2"))
	}
	c.rememberEvent("sess-1", []byte(`{"eventId":304,"conversationState":{}}`))
	c.rememberEvent("sess-1", []byte(`{"eventId":"303"}`))
	c.rememberEvent("sess-1", []byte(`{"eventId":"305","turnSettled":{}}`))
	if c.lastCursor("sess-1") != "305" {
		t.Fatalf("cursor %q", c.lastCursor("sess-1"))
	}
}
