package codex

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"testing"
	"time"
)

func TestCodexManagedSteer(t *testing.T) {
	for _, testcase := range []struct {
		name     string
		options  TurnOptions
		response string
		want     error
	}{
		{name: "confirmed", response: `{"result":{"turnId":"active-turn"}}`},
		{name: "same-settings", options: TurnOptions{Model: "provider/model", Effort: "xhigh"}, response: `{"result":{"turnId":"active-turn"}}`},
		{name: "wrong-turn", response: `{"result":{"turnId":"another-turn"}}`, want: ErrUnconfirmed},
		{name: "missing-receipt", response: `{"result":{}}`, want: ErrUnconfirmed},
		{name: "policy-change", options: TurnOptions{Execution: "full"}, want: ErrSteerOptions},
		{name: "model-change", options: TurnOptions{Model: "fixture/model"}, want: ErrSteerOptions},
		{name: "effort-change", options: TurnOptions{Effort: "high"}, want: ErrSteerOptions},
	} {
		t.Run(testcase.name, func(t *testing.T) {
			client, server := net.Pipe()
			t.Cleanup(func() { client.Close(); server.Close() })
			policy, err := executionFor("standard")
			if err != nil {
				t.Fatal(err)
			}
			turn := &FirstTurn{ID: idB, turn: "active-turn", policy: policy, settings: ModelSettings{Model: "provider/model", Effort: "xhigh"}, stdin: client, done: make(chan struct{}), pending: map[int]chan rpcReply{}}
			if testcase.response != "" {
				go func() {
					var request struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
						Params struct {
							Thread   string `json:"threadId"`
							Expected string `json:"expectedTurnId"`
							ClientID string `json:"clientUserMessageId"`
							Input    []struct {
								Type string `json:"type"`
								Text string `json:"text"`
							} `json:"input"`
						} `json:"params"`
					}
					if err := json.NewDecoder(server).Decode(&request); err != nil {
						t.Error(err)
						return
					}
					if request.Method != "turn/steer" || request.Params.Thread != idB || request.Params.Expected != "active-turn" || !ValidID(request.Params.ClientID) || len(request.Params.Input) != 1 || request.Params.Input[0].Text != "synthetic follow-up" {
						t.Error("unexpected live-input request")
					}
					var response rpcMessage
					if err := json.Unmarshal([]byte(testcase.response), &response); err != nil {
						t.Error(err)
						return
					}
					turn.reply(request.ID, response)
				}()
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			identifier, err := turn.Steer(ctx, "synthetic follow-up", testcase.options)
			if !errors.Is(err, testcase.want) || (err == nil && identifier != "active-turn") {
				t.Fatalf("Steer = %q, %v; want %v", identifier, err, testcase.want)
			}
		})
	}
}
