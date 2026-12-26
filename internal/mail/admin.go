package mail

// The admin entry: a unix socket (mode 0600) that only the mailbox's own
// user may use; the kernel says who connected (unixsock.PeerUID). One JSON
// request per connection, one JSON answer. The commands on the mailbox's
// computer (tether mailbox add, grant, release, …) are its only client;
// none of this is reachable from the participants' entry.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"time"

	"github.com/Miks221/tether-public/internal/unixsock"
)

// AdminRequest is one admin command.
type AdminRequest struct {
	Op   string          `json:"op"`
	Args json.RawMessage `json:"args,omitempty"`
}

// AdminReply is its answer.
type AdminReply struct {
	OK     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

const maxAdminRequest = 1 << 20

// Admin serves the admin socket.
type Admin struct {
	s   *Store
	uid int // the only user let in; the mailbox's own
	log *slog.Logger
}

// NewAdmin serves s to the user running the mailbox.
func NewAdmin(s *Store, log *slog.Logger) *Admin {
	if log == nil {
		log = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &Admin{s: s, uid: os.Getuid(), log: log}
}

// Serve answers connections on ln until ctx ends.
func (a *Admin) Serve(ctx context.Context, ln net.Listener) error {
	go func() {
		<-ctx.Done()
		ln.Close()
	}()
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return err
		}
		go a.handle(c)
	}
}

func (a *Admin) handle(c net.Conn) {
	defer c.Close()
	uid, err := unixsock.PeerUID(c)
	if err != nil || uid != a.uid {
		a.log.Warn("mail admin: a connection from another user was refused", "uid", uid)
		return
	}
	c.SetDeadline(time.Now().Add(30 * time.Second))
	var req AdminRequest
	dec := json.NewDecoder(io.LimitReader(bufio.NewReader(c), maxAdminRequest))
	reply := AdminReply{}
	if err := dec.Decode(&req); err != nil {
		reply.Error = "the request is not JSON"
	} else if res, err := a.do(req); err != nil {
		reply.Error = err.Error()
	} else {
		raw, _ := json.Marshal(res)
		reply.OK, reply.Result = true, raw
		if req.Op != "list" && req.Op != "status" && req.Op != "log" && req.Op != "show" && req.Op != "watch.list" {
			a.log.Info("mail admin", "op", req.Op)
		}
	}
	json.NewEncoder(c).Encode(reply)
}

func decodeAdmin(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := decodeArgs(raw, dst); err != nil {
		return fmt.Errorf("bad arguments: %v", err)
	}
	return nil
}

func (a *Admin) do(req AdminRequest) (any, error) {
	s := a.s
	switch req.Op {
	case "add":
		var in AddInput
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return map[string]string{"added": in.Name}, s.Add(in)
	case "rekey":
		var in struct {
			Name      string `json:"name"`
			KeySHA256 string `json:"key_sha256"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return map[string]string{"rekeyed": in.Name}, s.Rekey(in.Name, in.KeySHA256)
	case "remove":
		var in struct {
			Name string `json:"name"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return map[string]string{"removed": in.Name}, s.Remove(in.Name)
	case "list":
		ps, err := s.List()
		if err != nil {
			return nil, err
		}
		gs, err := s.Grants()
		return map[string]any{"participants": ps, "grants": gs}, err
	case "grant", "ungrant":
		var in struct {
			From string `json:"from"`
			To   string `json:"to"`
			Both bool   `json:"both"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		if req.Op == "grant" {
			return map[string]bool{"granted": true}, s.Grant(in.From, in.To, in.Both)
		}
		return map[string]bool{"ungranted": true}, s.Ungrant(in.From, in.To, in.Both)
	case "watch.add":
		var in struct {
			Machine     string   `json:"machine"`
			TokenSHA256 string   `json:"token_sha256"`
			Seats       []string `json:"seats"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return map[string]string{"added": in.Machine}, s.WatchAdd(in.Machine, in.TokenSHA256, in.Seats)
	case "watch.remove":
		var in struct {
			Machine string `json:"machine"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return map[string]string{"removed": in.Machine}, s.WatchRemove(in.Machine)
	case "watch.list":
		return s.WatchList()
	case "release":
		var in struct {
			IDs []string `json:"ids"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		if len(in.IDs) == 0 || len(in.IDs) > 200 {
			return nil, errors.New("name 1-200 message ids")
		}
		return s.AdminRelease(in.IDs)
	case "pause", "resume":
		return map[string]bool{"paused": req.Op == "pause"}, s.SetPaused(req.Op == "pause")
	case "status":
		return s.Status()
	case "log":
		var in struct {
			Limit int `json:"limit"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		return s.Log(in.Limit)
	case "show":
		var in struct {
			ID string `json:"id"`
		}
		if err := decodeAdmin(req.Args, &in); err != nil {
			return nil, err
		}
		r, err := s.Show(in.ID)
		if errors.Is(err, ErrUnknown) {
			return nil, errors.New("no such message")
		}
		return r, err
	}
	return nil, fmt.Errorf("unknown command %q", req.Op)
}

// AdminCall sends one command to the mailbox's admin socket and decodes
// the result into out. When nothing listens there, it says the mailbox is
// not running: the commands never open the database themselves.
func AdminCall(ctx context.Context, socket, op string, args, out any) error {
	var d net.Dialer
	c, err := d.DialContext(ctx, "unix", socket)
	if err != nil {
		return fmt.Errorf("the mailbox is not running (or %s is not its admin socket): %w", socket, err)
	}
	defer c.Close()
	if dl, ok := ctx.Deadline(); ok {
		c.SetDeadline(dl)
	} else {
		c.SetDeadline(time.Now().Add(60 * time.Second))
	}
	raw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	if err := json.NewEncoder(c).Encode(AdminRequest{Op: op, Args: raw}); err != nil {
		return fmt.Errorf("mailbox admin: %w", err)
	}
	var reply AdminReply
	if err := json.NewDecoder(io.LimitReader(c, 16<<20)).Decode(&reply); err != nil {
		return fmt.Errorf("mailbox admin: no answer (was the connection refused?): %w", err)
	}
	if !reply.OK {
		return errors.New(reply.Error)
	}
	if out != nil && len(reply.Result) > 0 {
		return json.Unmarshal(reply.Result, out)
	}
	return nil
}
