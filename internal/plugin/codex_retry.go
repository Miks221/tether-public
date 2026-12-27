package plugin

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/Miks221/tether-public/pkg/pluginsdk"
)

type CodexPolicy struct {
	service *process
	started time.Time
}

func (manager *Manager) CodexRetryPolicy() CodexPolicy {
	if manager == nil || manager.ctx.Err() != nil {
		return CodexPolicy{}
	}
	manager.mu.Lock()
	defer manager.mu.Unlock()
	var policy CodexPolicy
	for _, runtime := range manager.rts {
		runtime.mu.Lock()
		allowed := runtime.rec.Enabled && runtime.status == statusRunning && runtime.mf.Mode == modeService &&
			runtime.mf.hasPerm(permCodexRetry) && slices.Contains(runtime.rec.Permissions, permCodexRetry) &&
			runtime.proc != nil && runtime.proc.alive()
		if allowed {
			if policy.service != nil {
				runtime.mu.Unlock()
				return CodexPolicy{}
			}
			policy = CodexPolicy{service: runtime.proc, started: runtime.started}
		}
		runtime.mu.Unlock()
	}
	return policy
}

func (policy CodexPolicy) Covers(at time.Time) bool {
	return policy.service != nil && at.After(policy.started)
}

func (policy CodexPolicy) Delay(ctx context.Context, failure pluginsdk.CodexFailure) time.Duration {
	if policy.service == nil {
		return 0
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	raw, err := policy.service.call(ctx, "codex.failure", failure)
	var millis int64
	if err != nil || json.Unmarshal(raw, &millis) != nil || millis <= 0 || millis > int64(time.Hour/time.Millisecond) || failure.Kind == "billing" {
		return 0
	}
	return max(3*time.Second, time.Duration(millis)*time.Millisecond)
}
