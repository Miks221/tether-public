package plugin

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// process is one running plugin. Its stdout is a stream of JSON-RPC messages;
// its stdin carries the host's requests and the replies to the plugin's own
// calls. A line over 1 MiB ends the process.
type process struct {
	group   *procGroup
	cmd     *exec.Cmd
	stdin   io.WriteCloser
	writeMu sync.Mutex

	mu       sync.Mutex
	next     int64
	pending  map[int64]chan callResult
	dead     chan struct{}
	once     sync.Once
	expected bool
	stderr   *stderrLog
	onHost   func(method string, params json.RawMessage) (any, *rpcError)
}

func (m *Manager) startProcess(id, exe, dir string, perms []string) (*process, error) {
	state := m.opt.Node.PluginStateDir(id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return nil, err
	}
	log, err := openStderr(filepath.Join(state, "stderr.log"))
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(exe)
	cmd.Dir = dir
	cmd.Env = pluginEnviron(state)
	cmd.WaitDelay = 5 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		log.Close()
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		log.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		log.Close()
		return nil, err
	}
	group := newProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		log.Close()
		return nil, err
	}
	if err := group.attach(cmd); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		log.Close()
		return nil, err
	}
	permSet := make(map[string]bool, len(perms))
	for _, p := range perms {
		permSet[p] = true
	}
	proc := &process{
		group: group, cmd: cmd, stdin: stdin, pending: map[int64]chan callResult{},
		dead: make(chan struct{}), stderr: log,
	}
	proc.onHost = func(method string, params json.RawMessage) (any, *rpcError) {
		return m.handleHost(id, permSet, method, params)
	}
	var ioDone sync.WaitGroup
	ioDone.Add(1)
	go func() {
		defer ioDone.Done()
		_, _ = io.Copy(log, stderr)
	}()
	go proc.readLoop(stdout)
	go func() {
		err := cmd.Wait()
		ioDone.Wait()
		proc.finish(err)
	}()
	return proc, nil
}

func (p *process) alive() bool {
	select {
	case <-p.dead:
		return false
	default:
		return true
	}
}

func (p *process) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	p.mu.Lock()
	if !p.alive() {
		p.mu.Unlock()
		return nil, errExited
	}
	p.next++
	id := p.next
	ch := make(chan callResult, 1)
	p.pending[id] = ch
	p.mu.Unlock()
	body, err := json.Marshal(params)
	if err != nil {
		p.drop(id)
		return nil, err
	}
	req := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": json.RawMessage(body)}
	if err := writeJSON(&p.writeMu, p.stdin, req); err != nil {
		p.drop(id)
		return nil, err
	}
	select {
	case <-ctx.Done():
		p.drop(id)
		return nil, ctx.Err()
	case <-p.dead:
		return nil, errExited
	case res := <-ch:
		return res.result, res.err
	}
}

func (p *process) drop(id int64) {
	p.mu.Lock()
	delete(p.pending, id)
	p.mu.Unlock()
}

func (p *process) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		msg, err := readRPC(br)
		if err != nil {
			if p.group != nil {
				p.group.kill()
			}
			return
		}
		if msg.Method != "" {
			go p.serve(msg)
			continue
		}
		var id int64
		if len(msg.ID) == 0 || json.Unmarshal(msg.ID, &id) != nil {
			continue
		}
		p.mu.Lock()
		ch := p.pending[id]
		delete(p.pending, id)
		p.mu.Unlock()
		if ch == nil {
			continue
		}
		res := callResult{result: msg.Result}
		if msg.Error != nil {
			res.err = errString(cleanText(msg.Error.Message, 200))
		}
		ch <- res
	}
}

func (p *process) serve(msg rpcMessage) {
	var result any
	var rpcErr *rpcError
	if p.onHost != nil {
		result, rpcErr = p.onHost(msg.Method, msg.Params)
	} else {
		rpcErr = &rpcError{Code: -32601, Message: "method not found"}
	}
	if len(msg.ID) == 0 || string(msg.ID) == "null" {
		return
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": msg.ID}
	if rpcErr != nil {
		reply["error"] = rpcErr
	} else {
		if result == nil {
			result = map[string]any{}
		}
		reply["result"] = result
	}
	_ = writeJSON(&p.writeMu, p.stdin, reply)
}

func (p *process) finish(err error) {
	p.once.Do(func() {
		p.mu.Lock()
		for id, ch := range p.pending {
			delete(p.pending, id)
			ch <- callResult{err: errExited}
		}
		p.mu.Unlock()
		close(p.dead)
		if p.group != nil {
			p.group.release()
		}
		if p.stdin != nil {
			_ = p.stdin.Close()
		}
		if p.stderr != nil {
			_ = p.stderr.Close()
		}
		_ = err
	})
}

// stop ends the process because the host asked (idle, disable, close, tamper).
// The service loop does not count it as a crash.
func (p *process) stop() { p.end(true) }

// kill ends the process because an action timed out. A service plugin counts
// that toward its crash limit.
func (p *process) kill() { p.end(false) }

func (p *process) end(expected bool) {
	p.mu.Lock()
	if expected {
		p.expected = true
	}
	p.mu.Unlock()
	if p.group != nil {
		p.group.kill()
	} else if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.dead:
	case <-time.After(5 * time.Second):
	}
}

func (p *process) wasExpected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.expected
}

func (p *process) stderrBytes() int {
	if p.stderr == nil {
		return 0
	}
	return p.stderr.bytes()
}

type strErr string

func (e strErr) Error() string { return string(e) }

func errString(s string) error {
	if s == "" {
		return strErr("plugin failed")
	}
	return strErr(s)
}
