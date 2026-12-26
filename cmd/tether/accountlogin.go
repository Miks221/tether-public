package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctlock"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/cursoracct"
)

// loginAnswer is account.login's answer, started or read.
type loginAnswer struct {
	LoginID string          `json:"login_id"`
	URL     string          `json:"url"`
	State   string          `json:"state"`
	Expires int64           `json:"expires"`
	Result  json.RawMessage `json:"result"`
	Error   string          `json:"error"`
	Via     string          `json:"via"`
	Switch  string          `json:"switch"`
}

// accountLogin prints a Cursor login link, waits for the owner to approve
// it in a browser, and the node switches its computer to that account.
func accountLogin(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("account login", stderr)
	var targets string
	c.fs.StringVar(&targets, "targets", "", "desktop,cli (default desktop)")
	withCLI := c.fs.Bool("cli", false, "sign the Cursor CLI in too")
	restart := c.fs.Bool("restart", false, "close a running Cursor, write, start it again (unsaved editors are lost)")
	expect := c.fs.String("expect", "", "email the approved account must have")
	note := c.fs.String("note", "", "a note kept with the pool entry")
	open := c.fs.Bool("open", false, "also open the link in this computer's browser")
	id := c.fs.String("id", "", "wait for a login started earlier with --no-wait")
	wait := c.fs.Duration("wait", 15*time.Minute, "how long to wait for the approval")
	pos, err := parseInterleaved(c, args)
	if err != nil {
		return 2
	}
	if len(pos) > 1 || (len(pos) == 1 && pos[0] != acctpool.AppCursor) {
		fmt.Fprintln(stderr, "tether account login: only cursor signs in through a login link")
		return 2
	}
	o := accounts.LoginOptions{Targets: splitList(targets), Restart: *restart, Note: *note, Expect: *expect}
	if *withCLI {
		if len(o.Targets) == 0 {
			o.Targets = []string{accounts.TargetDesktop}
		}
		o.Targets = append(o.Targets, accounts.TargetCLI)
	}
	relayHost, nodeID, err := c.relayTarget()
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 2
	}
	base, err := c.nodeURL()
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 2
	}
	remote := c.target().remote()
	if *open && remote {
		fmt.Fprintln(stderr, "tether account login: --open opens the link here; with --node / --relay, open it in a browser yourself")
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 1
	}
	call := func(args any, within time.Duration) (json.RawMessage, error) {
		action := string(capability.AccountLogin)
		switch {
		case base != nil:
			return callRemote(cfg, base, action, args)
		case remote:
			return callRelay(cfg, relayHost, nodeID, action, args)
		default:
			return callNodeWithin(cfg, action, args, within)
		}
	}

	var a loginAnswer
	if *id == "" {
		start := map[string]any{"app": acctpool.AppCursor, "targets": o.Targets, "restart": o.Restart, "note": o.Note}
		if o.Expect != "" {
			start["expect"] = o.Expect
		}
		raw, err := call(start, cliTimeout)
		if errors.Is(err, errNodeDown) && !remote && !*c.noWait {
			return accountLoginHere(c, o, *open, *wait, stdout, stderr)
		}
		if err != nil {
			fmt.Fprintln(stderr, "tether account login:", err)
			return 1
		}
		if json.Unmarshal(raw, &a) != nil || a.LoginID == "" || a.URL == "" {
			fmt.Fprintln(stderr, "tether account login: unreadable answer from node")
			return 1
		}
		if *c.asJSON && *c.noWait {
			fmt.Fprintln(stdout, string(raw))
			return 0
		}
		showLoginLink(stdout, stderr, a.URL, time.UnixMilli(a.Expires), *open, a.Via, a.Switch)
		if *c.noWait {
			fmt.Fprintf(stdout, "login %s；确认后用 tether account login --id %s 看结果\n", a.LoginID, a.LoginID)
			return 0
		}
	} else {
		a.LoginID = *id
	}

	deadline := time.Now().Add(*wait)
	for {
		left := time.Until(deadline)
		if left <= 0 {
			fmt.Fprintln(stderr, "tether account login: still waiting for the approval; check again with --id", a.LoginID)
			return 1
		}
		step := min(left, 50*time.Second)
		raw, err := call(map[string]any{"login_id": a.LoginID, "wait_ms": step.Milliseconds()}, step+15*time.Second)
		if err != nil {
			fmt.Fprintln(stderr, "tether account login:", err)
			return 1
		}
		var r loginAnswer
		if json.Unmarshal(raw, &r) != nil {
			fmt.Fprintln(stderr, "tether account login: unreadable answer from node")
			return 1
		}
		if r.State == "pending" {
			continue
		}
		if *c.asJSON {
			fmt.Fprintln(stdout, string(raw))
		} else if len(r.Result) > 0 {
			printAccountAnswer(stdout, "switch", r.Result)
		}
		if r.State != "done" {
			fmt.Fprintf(stderr, "tether account login: %s\n", printable(loginFailLine(r.Error)))
			return 1
		}
		return switchedExit(r.Result)
	}
}

// accountLoginHere runs the login in this process when the node is down.
func accountLoginHere(c cliCommon, o accounts.LoginOptions, open bool, wait time.Duration, stdout, stderr io.Writer) int {
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 1
	}
	if err := accounts.CheckCursorTargets(o.Targets); err != nil {
		fmt.Fprintln(stderr, "tether account login: targets are desktop and cli")
		return 2
	}
	s := accounts.New(cfg)
	if _, err := acctpool.LoadKey(s.Pool.KeyPath); err != nil {
		fmt.Fprintln(stderr, accountPoolErrText(err))
		return 1
	}
	return loginWithoutNode(s, o, open, wait, *c.asJSON, stdout, stderr)
}

// loginWithoutNode runs the login in this process. The announcement's switch
// is only what Find sees before the link is shown. The write asks Switch to
// restart a desktop that is running then, and writes cold when it is not.
// The account lock is the same file the node takes. A held lock is busy:
// the session stays in the pool and Cursor is not restarted. This process
// cannot see conversations the node is generating.
func loginWithoutNode(s *accounts.Service, o accounts.LoginOptions, open bool, wait time.Duration, asJSON bool, stdout, stderr io.Writer) int {
	p, err := s.Web.Begin()
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 1
	}
	launch := cursoracct.Launcher(nil)
	if s.Desktop != nil {
		launch = s.Desktop.Launcher
	}
	restart, err := accounts.LoginWillRestart(launch, o.Targets)
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 1
	}
	sw := "cold"
	if restart {
		sw = "restart"
	}
	showLoginLink(stdout, stderr, p.URL, time.Now().Add(wait), open, "tether", sw)
	fmt.Fprintln(stderr, "节点没开，本进程看不到节点里的生成中计数。")
	ctx, cancel := context.WithTimeout(context.Background(), wait+2*time.Minute)
	defer cancel()
	sess, err := s.Web.Wait(ctx, p, wait)
	if errors.Is(err, cursoracct.ErrLoginTimeout) {
		fmt.Fprintln(stderr, "tether account login: nobody approved the login in time")
		return 1
	}
	if err != nil {
		fmt.Fprintln(stderr, "tether account login:", err)
		return 1
	}
	if s.LockPath != "" {
		f, ok, err := acctlock.Try(s.LockPath)
		if err != nil {
			fmt.Fprintln(stderr, "tether account login:", err)
			return 1
		}
		if !ok {
			if o.Expect != "" && s.Web.Check(ctx, sess).Email != o.Expect {
				fmt.Fprintln(stderr, "tether account login: 换到的不是预期账号")
				return 1
			}
			if _, addErr := s.AddCursor(ctx, sess, acctpool.SourceWebLogin, o.Note); addErr != nil {
				fmt.Fprintln(stderr, "tether account login:", addErr)
				return 1
			}
			fmt.Fprintln(stderr, "tether account login: busy")
			return 1
		}
		defer acctlock.Release(f)
	}
	res, err := s.SignInCursor(ctx, sess, o)
	var held *accounts.HoldError
	if errors.As(err, &held) {
		fmt.Fprintln(stderr, "tether account login: unavailable:", held.Error())
		return 1
	}
	if errors.Is(err, accounts.ErrBusy) {
		fmt.Fprintln(stderr, "tether account login: busy")
		return 1
	}
	return accountOut("switch", res, err, asJSON, stdout, stderr)
}

func loginFailLine(msg string) string {
	switch {
	case strings.Contains(msg, "没等到新账号邮箱"):
		return "没等到新账号邮箱"
	case strings.Contains(msg, "另一个账号"), strings.Contains(msg, "缓存邮箱"):
		return "Cursor 缓存邮箱要变成另一个账号，这次登录才算完成"
	default:
		return msg
	}
}

func showLoginLink(stdout, stderr io.Writer, u string, until time.Time, open bool, via, sw string) {
	fmt.Fprintf(stderr, "路线 via %s，switch %s。%s（%s 前有效）：\n", via, sw, loginRouteSentence(sw), until.Local().Format("15:04"))
	fmt.Fprintln(stdout, u)
	if open {
		_ = cursoracct.OpenBrowser(u)
	}
}

func loginRouteSentence(sw string) string {
	switch sw {
	case "restart":
		return "批准后会先关掉这台电脑上的 Cursor 再写入，没保存的编辑会丢"
	case "self":
		return "批准后由 Cursor 自己完成登录，tether 不重启 Cursor"
	default:
		return "批准后写入登录，不重启 Cursor"
	}
}

func switchedExit(raw json.RawMessage) int {
	var v accounts.Switched
	if json.Unmarshal(raw, &v) != nil {
		return 0
	}
	for _, t := range v.Targets {
		if t.Action == "error" {
			return 1
		}
	}
	return 0
}
