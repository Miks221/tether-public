//go:build !windows

package codex

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/Miks221/tether-public/internal/unixsock"
	"github.com/coder/websocket"
)

func dialShared(ctx context.Context, paths Paths) (io.ReadWriteCloser, error) {
	if paths.Home == "" {
		return nil, ErrNoShared
	}
	socket, err := sharedSocket(filepath.Join(paths.Home, "app-server-control", "app-server-control.sock"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoShared
		}
		return nil, err
	}
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		connection, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
		if err != nil {
			return nil, err
		}
		uid, err := unixsock.PeerUID(connection)
		if err != nil || uid != os.Getuid() {
			connection.Close()
			return nil, errPeer
		}
		return connection, nil
	}}
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	handshake, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	connection, response, err := websocket.Dial(handshake, "ws://localhost/rpc", &websocket.DialOptions{HTTPClient: client})
	transport.CloseIdleConnections()
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoShared
		}
		return nil, err
	}
	connection.SetReadLimit(maxLine)
	return &sharedStream{connection: connection, context: ctx}, nil
}

func sharedSocket(path string) (string, error) {
	parentPath, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	for directory := parentPath; ; directory = filepath.Dir(directory) {
		info, err := os.Stat(directory)
		if err != nil {
			return "", err
		}
		uid := owner(info)
		if !info.IsDir() || (uid != os.Getuid() && uid != 0) || (info.Mode().Perm()&0022 != 0 && (uid != 0 || info.Mode()&os.ModeSticky == 0)) {
			return "", errPeer
		}
		if directory == filepath.Dir(directory) {
			break
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		if owner(info) != os.Getuid() {
			return "", errPeer
		}
		parent, err := os.Stat(filepath.Dir(path))
		if err != nil || owner(parent) != os.Getuid() || parent.Mode().Perm()&0022 != 0 {
			return "", errPeer
		}
		target, err := filepath.EvalSymlinks(path)
		if err != nil {
			return "", err
		}
		return sharedSocket(target)
	}
	if err := checkSocket(path); err != nil {
		return "", err
	}
	return path, nil
}

type sharedStream struct {
	connection *websocket.Conn
	context    context.Context
	pending    []byte
}

func (stream *sharedStream) Read(target []byte) (int, error) {
	if len(target) == 0 {
		return 0, nil
	}
	if len(stream.pending) == 0 {
		kind, message, err := stream.connection.Read(stream.context)
		if err != nil {
			return 0, err
		}
		if kind != websocket.MessageText {
			return 0, errors.New("codex: unexpected shared app-server frame")
		}
		stream.pending = append(message, '\n')
	}
	count := copy(target, stream.pending)
	stream.pending = stream.pending[count:]
	return count, nil
}

func (stream *sharedStream) Write(message []byte) (int, error) {
	payload := message
	if len(payload) > 0 && payload[len(payload)-1] == '\n' {
		payload = payload[:len(payload)-1]
	}
	if err := stream.connection.Write(stream.context, websocket.MessageText, payload); err != nil {
		return 0, err
	}
	return len(message), nil
}

func (stream *sharedStream) Close() error { return stream.connection.CloseNow() }
