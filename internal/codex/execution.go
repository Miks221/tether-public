package codex

import "errors"

var ErrInterrupted = errors.New("codex: first turn interrupted")

type executionPolicy struct {
	approval string
	reviewer string
	network  bool
	full     bool
	readOnly bool
}

func executionFor(mode string) (executionPolicy, error) {
	policy := executionPolicy{approval: "on-request", reviewer: "user"}
	switch mode {
	case "", "standard":
	case "read-only":
		policy.readOnly = true
	case "network":
		policy.network = true
	case "auto":
		policy.reviewer = "auto_review"
	case "full":
		policy.approval = "never"
		policy.full = true
	default:
		return executionPolicy{}, errors.New("codex: invalid execution mode")
	}
	return policy, nil
}

func (policy executionPolicy) applyThread(params map[string]any, questions bool) {
	params["approvalPolicy"] = policy.approval
	params["approvalsReviewer"] = policy.reviewer
	config := map[string]any{}
	if questions {
		config["features.default_mode_request_user_input"] = true
	}
	if policy.readOnly {
		params["sandbox"] = "read-only"
	} else if policy.full {
		params["sandbox"] = "danger-full-access"
	} else {
		params["sandbox"] = "workspace-write"
		config["sandbox_workspace_write.network_access"] = policy.network
		config["sandbox_workspace_write.writable_roots"] = []string{}
	}
	params["config"] = config
}

func (policy executionPolicy) sandbox() map[string]any {
	if policy.readOnly {
		return map[string]any{"type": "readOnly", "networkAccess": false}
	}
	if policy.full {
		return map[string]any{"type": "dangerFullAccess"}
	}
	return map[string]any{"type": "workspaceWrite", "writableRoots": []string{}, "networkAccess": policy.network,
		"excludeTmpdirEnvVar": false, "excludeSlashTmp": false}
}

func (policy executionPolicy) matches(reply threadReply) bool {
	sandbox := reply.Sandbox
	if reply.Approval != policy.approval || reply.Reviewer != policy.reviewer || len(sandbox.Writable) != 0 {
		return false
	}
	if policy.readOnly {
		return sandbox.Type == "readOnly" && (sandbox.Network == nil || !*sandbox.Network)
	}
	if policy.full {
		return sandbox.Type == "dangerFullAccess" && sandbox.Network == nil
	}
	return sandbox.Type == "workspaceWrite" && sandbox.Writable != nil && sandbox.Network != nil && *sandbox.Network == policy.network
}
