package codex

import (
	"encoding/json"
	"testing"
)

func TestExecutionModes(t *testing.T) {
	for _, test := range []struct {
		mode, approval, reviewer, kind string
		network                        bool
	}{
		{"standard", "on-request", "user", "workspaceWrite", false},
		{"network", "on-request", "user", "workspaceWrite", true},
		{"auto", "on-request", "auto_review", "workspaceWrite", false},
		{"full", "never", "user", "dangerFullAccess", false},
	} {
		policy, err := executionFor(test.mode)
		if err != nil {
			t.Fatal(err)
		}
		params := map[string]any{}
		policy.applyThread(params, true)
		sandbox := policy.sandbox()
		if params["approvalPolicy"] != test.approval || params["approvalsReviewer"] != test.reviewer || sandbox["type"] != test.kind {
			t.Fatal(params, sandbox)
		}
		if test.mode != "full" && (params["config"].(map[string]any)["sandbox_workspace_write.network_access"] != test.network || sandbox["networkAccess"] != test.network) {
			t.Fatal("network mismatch")
		}
		params["sandbox"] = sandbox
		data, _ := json.Marshal(params)
		var reply threadReply
		if json.Unmarshal(data, &reply) != nil || !policy.matches(reply) {
			t.Fatal(string(data))
		}
		reply.Reviewer = "unknown"
		if policy.matches(reply) {
			t.Fatal("unexpected reviewer")
		}
		reply.Reviewer = test.reviewer
		reply.Sandbox.Writable = []string{"/extra"}
		if policy.matches(reply) {
			t.Fatal("unexpected writable root")
		}
	}
	if _, err := executionFor("unknown"); err == nil {
		t.Fatal("unknown mode")
	}
}
