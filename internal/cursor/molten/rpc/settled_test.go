package rpc

import (
	"context"
	"strings"
	"testing"
)

func settledClient() *Client {
	p := Profile{Attach: AttachFields{
		Session: "sessionId", Update: "interactionUpdate", Delta: "textDelta",
		Text: "text", Ended: "turnEnded", Settled: "turnSettled",
		Tool: "toolCallStarted", Partial: "partialToolCall",
		Event: "eventId", Cursor: "lastEventId", Started: "turnStarted",
		Failure: FailureFields{
			Turn: "turnId", Outcome: "outcome", Error: "error",
			Kind: "kind", Action: "action", Connect: "connectCode", Retryable: "isRetryable",
			Title: "title", Detail: "detail",
		},
	}}
	return &Client{cfg: Config{Profile: p}}
}

func TestAttachSettledFrames(t *testing.T) {
	c := settledClient()
	freeTitle := "Model unavailable on Free"
	freeDetail := "Free includes Grok 4.7, Grok 4.6, and Auto with fixed settings."
	cases := []struct {
		name string
		raw  string
		want *TurnSettled
	}{
		{
			name: "no error",
			raw:  `{"eventId":"11","turnSettled":{"turnId":"t1","outcome":"AGENT_HOST_TURN_OUTCOME_FAILED"}}`,
			want: &TurnSettled{Turn: "t1", Outcome: "AGENT_HOST_TURN_OUTCOME_FAILED"},
		},
		{
			name: "retriable",
			raw:  `{"eventId":"12","turnSettled":{"turnId":"t2","outcome":"AGENT_HOST_TURN_OUTCOME_FAILED","error":{"kind":"RetriableError","isRetryable":true,"connectCode":"unavailable","title":"try again","detail":"later"}}}`,
			want: &TurnSettled{
				Turn: "t2", Outcome: "AGENT_HOST_TURN_OUTCOME_FAILED",
				Err: &TurnError{Kind: "RetriableError", ConnectCode: "unavailable", Retryable: true, Title: "try again", Detail: "later"},
			},
		},
		{
			name: "free plan",
			raw:  `{"eventId":"13","turnSettled":{"turnId":"t3","outcome":"AGENT_HOST_TURN_OUTCOME_FAILED","error":{"kind":"ActionRequiredError","connectCode":"resource_exhausted","title":"` + freeTitle + `","detail":"` + freeDetail + `"}}}`,
			want: &TurnSettled{
				Turn: "t3", Outcome: "AGENT_HOST_TURN_OUTCOME_FAILED",
				Err: &TurnError{Kind: "ActionRequiredError", ConnectCode: "resource_exhausted", Title: freeTitle, Detail: freeDetail},
			},
		},
		{
			name: "login",
			raw:  `{"eventId":"14","turnSettled":{"turnId":"t4","outcome":"AGENT_HOST_TURN_OUTCOME_FAILED","error":{"kind":"ActionRequiredError","action":"login","title":"Sign in","detail":"session expired"}}}`,
			want: &TurnSettled{
				Turn: "t4", Outcome: "AGENT_HOST_TURN_OUTCOME_FAILED",
				Err: &TurnError{Kind: "ActionRequiredError", Action: "login", Title: "Sign in", Detail: "session expired"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ev, ok := c.attachEvent([]byte(tc.raw))
			if !ok || !ev.Ended || ev.Text != "" {
				t.Fatalf("event %+v ok=%v", ev, ok)
			}
			if ev.Settled == nil || ev.Settled.Err == nil && tc.want.Err != nil || ev.Settled.Turn != tc.want.Turn || ev.Settled.Outcome != tc.want.Outcome {
				t.Fatalf("settled %+v", ev.Settled)
			}
			if tc.want.Err == nil {
				if ev.Settled.Err != nil {
					t.Fatalf("err %+v", ev.Settled.Err)
				}
				return
			}
			got := ev.Settled.Err
			if *got != *tc.want.Err {
				t.Fatalf("err %+v", got)
			}
		})
	}
}

func TestAttachSettledSkippedWithoutNames(t *testing.T) {
	p := settledClient().cfg.Profile
	p.Attach.Failure = FailureFields{}
	c := &Client{cfg: Config{Profile: p}}
	ev, ok := c.attachEvent([]byte(`{"eventId":"11","turnSettled":{"turnId":"t1","outcome":"AGENT_HOST_TURN_OUTCOME_FAILED","error":{"kind":"RetriableError","title":"secret title"}}}`))
	if !ok || !ev.Ended || ev.Settled != nil {
		t.Fatalf("event %+v ok=%v", ev, ok)
	}
}

func TestAttachTurnEndedIsNotSettled(t *testing.T) {
	c := settledClient()
	ev, ok := c.attachEvent([]byte(`{"interactionUpdate":{"turnEnded":{}}}`))
	if !ok || !ev.Ended || ev.Settled != nil {
		t.Fatalf("event %+v ok=%v", ev, ok)
	}
}

func TestSettledReadOmitsCursor(t *testing.T) {
	c := settledClient()
	c.rememberEvent("mol1", []byte(`{"eventId":"11","turnSettled":{}}`))
	if !c.HasEventCursor("mol1") {
		t.Fatal("cursor was not stored")
	}
	plain, err := c.attachBody(context.Background(), "mol1")
	if err != nil || !strings.Contains(string(plain), `"lastEventId":"11"`) {
		t.Fatalf("body %s err %v", plain, err)
	}
	snap, err := c.attachBody(WithSettledRead(context.Background()), "mol1")
	if err != nil || strings.Contains(string(snap), "lastEventId") {
		t.Fatalf("snapshot body %s err %v", snap, err)
	}
	if !strings.Contains(string(snap), `"sessionId":"mol1"`) {
		t.Fatalf("snapshot body %s", snap)
	}
}
