package plugin

import (
	"encoding/json"
	"time"

	"github.com/Miks221/tether-public/internal/protocol"
)

const (
	jobTTL = 30 * time.Minute
	jobMax = 64

	jobRunning = "running"
	jobDone    = "done"
	jobFailed  = "failed"
)

// job is one action that outlived the 45s synchronous window. The result
// stays here and is not put on the plugin.job event.
type job struct {
	id      string
	plugin  string
	action  string
	device  string
	remote  bool
	started time.Time
	done    time.Time
	state   string
	result  json.RawMessage
	err     *protocol.Error
}

// JobView is what plugin.job returns. Result is absent while the action runs
// and absent from the event that announces completion.
type JobView struct {
	Job     string          `json:"job"`
	Plugin  string          `json:"plugin"`
	Action  string          `json:"action"`
	State   string          `json:"state"`
	Running bool            `json:"running"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *protocol.Error `json:"error,omitempty"`
}

func (j *job) view() JobView {
	v := JobView{Job: j.id, Plugin: j.plugin, Action: j.action, State: j.state, Running: j.state == jobRunning}
	if j.state != jobRunning {
		v.Result = j.result
		v.Error = j.err
	}
	return v
}

// visible is the originating device, or any local caller. Another device
// gets the same answer as a missing job.
func (j *job) visible(c Caller) bool {
	if !c.Remote {
		return true
	}
	return j.remote && j.device != "" && j.device == c.Device
}

func (m *Manager) putJob(j *job) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.jobs[j.id] = j
	m.pruneJobsLocked(m.now())
}

func (m *Manager) finishJob(id, state string, result json.RawMessage, perr *protocol.Error) *job {
	m.mu.Lock()
	j := m.jobs[id]
	if j == nil {
		m.mu.Unlock()
		return nil
	}
	j.state = state
	j.done = m.now()
	j.result = result
	j.err = perr
	m.mu.Unlock()
	m.opt.event(EventJob, map[string]any{
		"plugin": j.plugin,
		"action": j.action,
		"job":    j.id,
		"state":  state,
		"device": j.device,
	})
	return j
}

func (m *Manager) pruneJobsLocked(now time.Time) {
	for id, j := range m.jobs {
		if !j.done.IsZero() && now.Sub(j.done) > jobTTL {
			delete(m.jobs, id)
		}
	}
	for len(m.jobs) > jobMax {
		var oldest *job
		for _, j := range m.jobs {
			if j.state == jobRunning {
				continue
			}
			if oldest == nil || j.done.Before(oldest.done) {
				oldest = j
			}
		}
		if oldest == nil {
			return
		}
		delete(m.jobs, oldest.id)
	}
}
