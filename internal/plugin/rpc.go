package plugin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

const maxLine = 1 << 20

var (
	errTampered    = errors.New("tampered")
	errBroken      = errors.New("broken")
	errStopped     = errors.New("stopped")
	errExited      = errors.New("plugin exited")
	errTimeout     = errors.New("timed out")
	errBadFrame    = errors.New("bad frame")
	errLineTooLong = errors.New("line too long")
)

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

type rpcMessage struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type callResult struct {
	result json.RawMessage
	err    error
}

func readRPC(r *bufio.Reader) (rpcMessage, error) {
	for {
		line, err := readLine(r, maxLine)
		if err != nil {
			return rpcMessage{}, err
		}
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var msg rpcMessage
		if json.Unmarshal(line, &msg) != nil || msg.JSONRPC != "2.0" {
			return rpcMessage{}, errBadFrame
		}
		return msg, nil
	}
}

func readLine(r *bufio.Reader, max int) ([]byte, error) {
	var buf []byte
	for {
		frag, err := r.ReadSlice('\n')
		buf = append(buf, frag...)
		payload := bytes.TrimSuffix(bytes.TrimSuffix(buf, []byte("\n")), []byte("\r"))
		if len(payload) > max {
			return nil, errLineTooLong
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			if err == io.EOF && len(buf) == 0 {
				return nil, io.EOF
			}
			if err == io.EOF {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		return payload, nil
	}
}

func writeJSON(mu *sync.Mutex, w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(b) > maxLine {
		return errLineTooLong
	}
	mu.Lock()
	defer mu.Unlock()
	_, err = w.Write(append(b, '\n'))
	return err
}

func sameSet(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	n := make(map[string]int, len(a))
	for _, x := range a {
		n[x]++
	}
	for _, x := range b {
		n[x]--
		if n[x] < 0 {
			return false
		}
	}
	for _, c := range n {
		if c != 0 {
			return false
		}
	}
	return true
}

func actionNames(mf Manifest) []string {
	out := make([]string, len(mf.Actions))
	for i, a := range mf.Actions {
		out[i] = a.Name
	}
	return out
}
