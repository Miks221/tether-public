package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"time"
)

// pluginEnviron is the only environment a plugin process receives, plus the
// state directory it may write. Nothing else from the node (tokens, config
// paths, the local RPC token) is passed through.
func pluginEnviron(state string) []string {
	keys := []string{"PATH", "SystemRoot", "TEMP", "TMP", "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"}
	env := make([]string, 0, len(keys)+1)
	for _, k := range keys {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	return append(env, "TETHER_PLUGIN_STATE="+state)
}

func (m *Manager) ensureLoop(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	if rt.mf.Mode != modeService || !rt.rec.Enabled || rt.loop ||
		rt.status == statusTampered || rt.status == statusCrashed || rt.status == statusBroken {
		rt.mu.Unlock()
		return
	}
	rt.loop = true
	gen := rt.gen
	rt.mu.Unlock()
	go m.serviceLoop(id, gen)
}

func (m *Manager) serviceLoop(id string, gen int) {
	defer func() {
		rt := m.runtime(id)
		if rt == nil {
			return
		}
		rt.mu.Lock()
		if rt.gen == gen {
			rt.loop = false
		}
		rt.mu.Unlock()
	}()
	backoff := m.opt.backoff()
	var crashes []time.Time
	for {
		if !m.loopAlive(id, gen) {
			return
		}
		started := time.Now()
		_, err := m.boot(id)
		if err != nil && (errors.Is(err, errTampered) || errors.Is(err, errBroken) || errors.Is(err, errStopped)) {
			return
		}
		var proc *process
		if err == nil {
			rt := m.runtime(id)
			if rt == nil {
				return
			}
			rt.mu.Lock()
			proc = rt.proc
			hasRequirements := len(rt.mf.Requires.Capabilities) > 0 && rt.mf.hasPerm(permPatch)
			rt.mu.Unlock()
			if proc != nil {
				// A legacy transform can boot this very process. Its startMu
				// must have been released before calling into the installer.
				if hasRequirements {
					_ = m.syncPatch(m.ctx)
				}
				<-proc.dead
			}
		}
		if !m.loopAlive(id, gen) {
			return
		}
		if proc != nil && proc.wasExpected() {
			return
		}
		if proc != nil && time.Since(started) >= crashWindow {
			crashes = nil
			backoff = m.opt.backoff()
		}
		now := time.Now()
		crashes = keepRecent(crashes, now)
		crashes = append(crashes, now)
		if len(crashes) >= crashLimit {
			m.setStatus(id, statusCrashed, "exited 5 times in 10 minutes")
			return
		}
		timer := time.NewTimer(backoff)
		select {
		case <-m.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if backoff < maxBackoff {
			backoff *= 2
			if backoff > maxBackoff {
				backoff = maxBackoff
			}
		}
	}
}

func (m *Manager) loopAlive(id string, gen int) bool {
	if m.ctx.Err() != nil {
		return false
	}
	rt := m.runtime(id)
	if rt == nil {
		return false
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.gen == gen && rt.rec.Enabled && rt.mf.Mode == modeService &&
		rt.status != statusTampered && rt.status != statusCrashed && rt.status != statusBroken
}

func keepRecent(in []time.Time, now time.Time) []time.Time {
	var out []time.Time
	for _, t := range in {
		if now.Sub(t) < crashWindow {
			out = append(out, t)
		}
	}
	return out
}

// boot starts the plugin if it is not already running, then checks the
// handshake. The tree hash is recomputed first: a mismatch is tampered and
// the process is not started.
func (m *Manager) boot(id string) (*process, error) {
	rt := m.runtime(id)
	if rt == nil {
		return nil, errStopped
	}
	rt.mu.Lock()
	if !rt.rec.Enabled || rt.status == statusDisabled {
		rt.mu.Unlock()
		return nil, errStopped
	}
	if rt.status == statusTampered {
		rt.mu.Unlock()
		return nil, errTampered
	}
	if rt.status == statusCrashed || rt.status == statusBroken {
		st := rt.status
		rt.mu.Unlock()
		if st == statusCrashed {
			return nil, errStopped
		}
		return nil, errBroken
	}
	gen := rt.gen
	exe, execErr := rt.mf.ExecFile(rt.dir)
	perms := append([]string{}, rt.rec.Permissions...)
	names := actionNames(rt.mf)
	rt.mu.Unlock()
	if execErr != nil {
		m.setStatus(id, statusBroken, "executable is missing")
		return nil, errBroken
	}
	sum, hashErr := TreeHash(rt.dir)
	rt.mu.Lock()
	hashOK := hashErr == nil && sum == rt.rec.Hash && rt.gen == gen
	rt.mu.Unlock()
	if !hashOK {
		m.markTampered(id)
		return nil, errTampered
	}

	rt.startMu.Lock()
	defer rt.startMu.Unlock()
	rt.mu.Lock()
	if rt.gen != gen {
		rt.mu.Unlock()
		return nil, errStopped
	}
	if rt.proc != nil && rt.proc.alive() {
		p := rt.proc
		rt.mu.Unlock()
		return p, nil
	}
	rt.mu.Unlock()

	p, err := m.startProcess(id, exe, rt.dir, perms)
	if err != nil {
		m.setStatus(id, statusBroken, cleanText(err.Error(), 200))
		return nil, errBroken
	}
	ctx, cancel := context.WithTimeout(m.ctx, handshakeTimeout)
	raw, callErr := p.call(ctx, "initialize", map[string]any{
		"protocol":     1,
		"plugin":       id,
		"state_dir":    m.opt.Node.PluginStateDir(id),
		"os":           runtime.GOOS,
		"host_version": m.opt.HostVersion,
		"permissions":  perms,
	})
	cancel()
	if callErr != nil {
		p.stop()
		m.setStatus(id, statusBroken, "handshake failed")
		return nil, errBroken
	}
	var hello struct {
		Protocol int      `json:"protocol"`
		Actions  []string `json:"actions"`
	}
	if json.Unmarshal(raw, &hello) != nil || hello.Protocol != 1 || !sameSet(hello.Actions, names) {
		p.stop()
		m.setStatus(id, statusBroken, "handshake actions do not match the manifest")
		return nil, errBroken
	}
	rt.mu.Lock()
	if rt.gen != gen {
		rt.mu.Unlock()
		p.stop()
		return nil, errStopped
	}
	rt.proc = p
	rt.started = m.now()
	rt.status = statusRunning
	rt.reason = ""
	m.subscribeLocked(rt, p)
	rt.mu.Unlock()
	m.syncActions()
	m.emitChanged(id)
	m.log.Info("plugin started", "plugin", id)
	go func() {
		<-p.dead
		m.log.Info("plugin stopped", "plugin", id, "stderr_bytes", p.stderrBytes())
		m.clearProc(id, p)
	}()
	return p, nil
}

func (m *Manager) markTampered(id string) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	rt.gen++
	rt.status = statusTampered
	rt.reason = "tree hash does not match the installed plugin"
	p := rt.proc
	rt.proc = nil
	rt.mu.Unlock()
	if p != nil {
		p.stop()
	}
	m.syncActions()
	m.emitChanged(id)
	_ = m.syncPatch(m.ctx)
	m.log.Warn("plugin tampered", "plugin", id)
}

func (m *Manager) clearProc(id string, p *process) {
	rt := m.runtime(id)
	if rt == nil {
		return
	}
	rt.mu.Lock()
	changed := false
	hasRequirements := len(rt.mf.Requires.Capabilities) > 0 && rt.mf.hasPerm(permPatch)
	if rt.proc == p {
		rt.proc = nil
		if rt.status == statusRunning {
			if rt.rec.Enabled {
				rt.status = statusStopped
			} else {
				rt.status = statusDisabled
			}
			changed = true
		}
	}
	rt.mu.Unlock()
	if changed {
		if hasRequirements && m.ctx.Err() == nil {
			_ = m.syncPatch(m.ctx)
		}
		m.emitChanged(id)
	}
}
