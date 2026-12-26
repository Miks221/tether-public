package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/Miks221/tether-public/internal/accounts"
	"github.com/Miks221/tether-public/internal/acctpool"
	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/cursoracct"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/kiroacct"
)

const accountUsage = `usage:
  tether account init                      start a new pool on this computer
  tether account key [--file F]            print (or write to F) the code another computer joins with
  tether account join [--file F]           join the pool with that code (stdin or F)
  tether account list [--app cursor|kiro|antigravity|codex] [--json]
  tether account add cursor --web [--note N]       Cursor's login page in the browser
  tether account add kiro [--file F] [--note N]    Kiro account export(s) (stdin or F)
  tether account capture cursor|kiro|antigravity|codex [--note N]
  tether account capture cursor --from cli [--note N]
  tether account switch KEY [--cli] [--targets T] [--restart] [--app A] [--json]
  tether account login [cursor] [--cli] [--targets T] [--restart] [--expect EMAIL] [--note N] [--open] [--no-wait] [--wait D] [--json]
                                           print a Cursor login link; approve it in a browser and
                                           this computer switches to that account (tether account login --id ID waits)
  tether account remove KEY [--app A]
  tether account check [KEY]               ask Cursor whether its entries still work
  tether account sync                      bring this computer and the mailbox level
  tether account roster on|off|status      share devices, computers and push among the computers
  tether account computers [--json]        the computers of the account roster, and which one trusts which
  tether account computers trust ID        trust another computer (its id from tether status on it)
  tether account computers rm ID           stop every computer of the account trusting it

The account pool is shared by every computer that joined it: entries are
sealed with the pool key (only those computers hold it) and stored in the
mailbox (node.toml [mail]), so a Cursor web login done once serves every
computer. KEY is an entry id, an id prefix or the email.

The account roster (off until roster on; turn it on once every computer runs
a tether that knows it, an older one refuses the pool after that) lets a
device paired on one computer work on all of them, under each one's own
account grants. Every roster record is signed by the computer that made it,
and a computer takes only the records of computers it trusts: one that joined
with a code from key trusts the computer that gave it, and is trusted back;
trust passes on (a computer trusted by one you trust is trusted). A computer
that joined otherwise is trusted with computers trust, on a computer that
already is. roster off drops the roster from the pool (devices taken in stay).

switch signs this computer in as the entry. Cursor: the desktop by default
(the cursor://cursorAuth deeplink while it runs, a direct write while it does
not); --cli also signs the Cursor CLI in, --targets desktop,cli picks
explicitly, --restart closes a running Cursor (unsaved editors are lost after
10 s) and writes instead. Kiro: --targets ide,cli,crew (default all).
Antigravity and Codex replace this computer's sign-in; --restart quits the
app, writes, and opens it again.

list, switch and login take --node / --relay to run on another computer's
node (account.switch must be granted to the device: tether devices grant ID
account.switch; account.login is granted by default). Anyone may see the
login link; whoever approves it signs that computer in as themselves.
Tokens never appear in any output.
`

func cmdAccount(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, accountUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "list", "switch":
		return accountRemoteVerb(verb, rest, stdout, stderr)
	case "login":
		return accountLogin(rest, stdout, stderr)
	case "init", "key", "join", "add", "capture", "remove", "check", "sync", "roster":
		return accountLocalVerb(verb, rest, stdin, stdout, stderr)
	case "computers":
		return accountComputers(rest, stdout, stderr)
	}
	fmt.Fprint(stderr, accountUsage)
	return 2
}

// accountComputers lists the computers of the account roster on this
// computer's node, trusts one or withdraws one; all local only.
func accountComputers(args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("account computers", "the account roster is managed on the owner's computers only", stderr)
	sub := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	action := map[string]string{"trust": "account.computers.trust", "rm": "account.computers.rm"}[sub]
	switch {
	case sub == "":
		return cliRun("account computers", c, args, stdout, stderr, noArgs("account.computers.list", nil), printComputers)
	case action == "":
		fmt.Fprint(stderr, accountUsage)
		return 2
	}
	var id string
	build := func(rest []string) (string, any, error) {
		if len(rest) == 0 || strings.HasPrefix(rest[0], "-") {
			return "", nil, errors.New("computer id required (see tether account computers)")
		}
		id, rest = rest[0], rest[1:]
		if err := c.fs.Parse(rest); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		return action, map[string]any{"id": id}, nil
	}
	return cliRun("account computers "+sub, c, args, stdout, stderr, build, func(w io.Writer, _ json.RawMessage) {
		if sub == "trust" {
			fmt.Fprintf(w, "this computer trusts %s and vouches for it: the computers that trust this one take its devices at their next sync\n", id)
			return
		}
		fmt.Fprintf(w, "%s is withdrawn: the computers that trust this one stop taking its records at their next sync, and pages stop adding it.\nIt still holds the pool key (it can read the sign-ins in the pool).\n", id)
	})
}

func printComputers(w io.Writer, res json.RawMessage) {
	var r struct {
		Roster    bool `json:"roster"`
		Computers []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Relay   string `json:"relay"`
			Self    bool   `json:"self"`
			Trusted bool   `json:"trusted"`
			Direct  bool   `json:"direct"`
			Removed bool   `json:"removed"`
			Current bool   `json:"current"`
			Applied int64  `json:"applied"`
		} `json:"computers"`
		Devices int   `json:"devices"`
		Online  bool  `json:"online"`
		Synced  int64 `json:"synced"`
	}
	_ = json.Unmarshal(res, &r)
	if !r.Roster {
		fmt.Fprintln(w, "the account roster is off (tether account roster on, once every computer runs this tether)")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tNAME\tRELAY\tTRUST\tROSTER STATE\t")
	for _, c := range r.Computers {
		trust := "not trusted"
		switch {
		case c.Self:
			trust = "this computer"
		case c.Removed:
			trust = "withdrawn"
		case c.Direct:
			trust = "trusted"
		case c.Trusted:
			trust = "vouched for"
		}
		state := "never applied"
		if c.Applied > 0 {
			state = "behind since " + time.UnixMilli(c.Applied).Format("01-02 15:04")
			if c.Current {
				state = "current"
			}
		}
		relay := c.Relay
		if relay == "" {
			relay = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t\n", c.ID, printable(clip(oneLine(c.Name), 40)), printable(relay), trust, state)
	}
	tw.Flush()
	fmt.Fprintf(w, "\n%d device(s) in the account roster", r.Devices)
	if !r.Online {
		fmt.Fprint(w, " (the pool is out of reach: this is the copy kept here)")
	}
	fmt.Fprintln(w)
	if r.Synced > 0 {
		fmt.Fprintln(w, "last sync with the pool:", time.UnixMilli(r.Synced).Format("2006-01-02 15:04:05"))
	}
	fmt.Fprintln(w, "ROSTER STATE: whether that computer has taken in what this one sees (a revocation reaches it at its next sync).")
}

func trustPath(cfg config.Node) string {
	return filepath.Join(cfg.Paths.Config, acctpool.TrustFileName)
}

// trustIssuer makes this computer trust the computer a tpk2 code came from,
// and keeps the nonce to prove to it; the issuer's id, "" for a tpk1 code.
func trustIssuer(cfg config.Node, code string) (string, error) {
	_, iss, err := acctpool.ParseJoinCode(code)
	if err != nil || iss == nil {
		return "", err
	}
	_, err = acctpool.UpdateTrust(trustPath(cfg), func(tf *acctpool.TrustFile) (bool, error) {
		tf.Add(iss.ID, identity.EncodePublic(iss.Key), "joined", time.Now())
		tf.Joined = &acctpool.Joined{Issuer: iss.ID, Nonce: base64.StdEncoding.EncodeToString(iss.Nonce)}
		return true, nil
	})
	return iss.ID, err
}

// accountRoster turns the account roster on or off: this computer signs the
// switch, and it holds for every computer that trusts this one.
func accountRoster(ctx context.Context, cfg config.Node, store *acctpool.Store, how string, stdout, stderr io.Writer) int {
	if how != "status" && how != "on" && how != "off" {
		fmt.Fprint(stderr, accountUsage)
		return 2
	}
	id, err := identity.Load(cfg.IdentityPath())
	if err != nil {
		fmt.Fprintln(stderr, "tether account roster: this computer has no node identity (tether init):", err)
		return 1
	}
	trusted := func(d acctpool.Doc) map[string]bool {
		tf, err := acctpool.LoadTrust(trustPath(cfg))
		if err != nil {
			tf = acctpool.TrustFile{}
		}
		t, _ := d.TrustedBy(id.ID(), tf.IDs())
		return t
	}
	var d acctpool.Doc
	var st acctpool.SyncState
	if how == "status" {
		d, st, err = store.Load(ctx)
	} else {
		d, st, err = store.Update(ctx, func(d *acctpool.Doc) (bool, error) {
			return d.SetRoster(id, trusted(*d), how == "on", time.Now()), nil
		})
	}
	if err != nil {
		fmt.Fprintln(stderr, "tether account roster:", err)
		return 1
	}
	on := d.RosterOnFor(trusted(d))
	switch {
	case how == "status" && on:
		fmt.Fprintln(stdout, "the account roster is on")
	case how == "status":
		fmt.Fprintln(stdout, "the account roster is off")
	case on:
		fmt.Fprintln(stdout, "the account roster is on: computers that trust this one take it up at their next sync (within a minute).\nA tether that predates it now refuses the pool; tether account roster off undoes that.")
	default:
		fmt.Fprintln(stdout, "the account roster is off: computers that trust this one stop following it; devices they took in stay until revoked")
	}
	if on && !d.RosterOn() {
		fmt.Fprintln(stdout, "the pool is still sealed in the old format: a computer this one does not trust says off (a tether that predates the roster can still write it)")
	}
	printSync(stdout, st)
	return 0
}

// parseInterleaved parses flags given before and after positional arguments.
// FlagSet.Parse may be called only once, so the two kinds are split first.
func parseInterleaved(c cliCommon, args []string) ([]string, error) {
	value := map[string]bool{}
	c.fs.VisitAll(func(f *flag.Flag) {
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			return
		}
		value[f.Name] = true
	})
	var flags, pos []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			pos = append(pos, args[i+1:]...)
			break
		}
		if a == "-" || !strings.HasPrefix(a, "-") {
			pos = append(pos, a)
			continue
		}
		name, _, eq := strings.Cut(strings.TrimLeft(a, "-"), "=")
		flags = append(flags, a)
		if !eq && value[name] && i+1 < len(args) && !strings.HasPrefix(args[i+1], "-") {
			i++
			flags = append(flags, args[i])
		}
	}
	if err := c.fs.Parse(flags); err != nil {
		return nil, err
	}
	return pos, nil
}

func splitList(s string) []string {
	var out []string
	for _, t := range strings.Split(s, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func accountRemoteVerb(verb string, rest []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("account "+verb, stderr)
	app := c.fs.String("app", "", "cursor, kiro, antigravity or codex")
	var targets string
	var withCLI, restart bool
	if verb == "switch" {
		c.fs.StringVar(&targets, "targets", "", "cursor: desktop,cli; kiro: ide,cli,crew; antigravity and codex: login")
		c.fs.BoolVar(&withCLI, "cli", false, "cursor: sign the Cursor CLI in too")
		c.fs.BoolVar(&restart, "restart", false, "cursor: close a running Cursor, write, start it again")
	}
	pos, err := parseInterleaved(c, rest)
	if err != nil {
		return 2
	}
	var action string
	var payload any
	switch verb {
	case "list":
		if len(pos) != 0 {
			fmt.Fprint(stderr, accountUsage)
			return 2
		}
		action, payload = string(capability.AccountList), map[string]string{"app": *app}
	case "switch":
		if len(pos) != 1 {
			fmt.Fprint(stderr, accountUsage)
			return 2
		}
		o := accounts.SwitchOptions{App: *app, Key: pos[0], Targets: splitList(targets), Restart: restart}
		if withCLI {
			if len(o.Targets) == 0 {
				o.Targets = []string{accounts.TargetDesktop}
			}
			o.Targets = append(o.Targets, accounts.TargetCLI)
		}
		action, payload = string(capability.AccountSwitch), o
	}
	if c.target().remote() {
		return cliExec("account "+verb, c, stdout, stderr, func([]string) (string, any, error) { return action, payload, nil },
			func(w io.Writer, raw json.RawMessage) { printAccountAnswer(w, verb, raw) })
	}

	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether account:", err)
		return 1
	}
	s := accounts.New(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	var res any
	switch verb {
	case "list":
		res, err = s.List(ctx, *app)
	case "switch":
		res, err = s.Switch(ctx, payload.(accounts.SwitchOptions))
	}
	return accountOut(verb, res, err, *c.asJSON, stdout, stderr)
}

func accountLocalVerb(verb string, rest []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("account "+verb, "the pool key and sign-ins are handled on their own computer only", stderr)
	file := c.fs.String("file", "", "read from (key: write to) this file instead of stdin")
	note := c.fs.String("note", "", "a note kept with the entry")
	app := c.fs.String("app", "", "cursor, kiro, antigravity or codex")
	web := c.fs.Bool("web", false, "add cursor: open Cursor's login page in the browser")
	wait := c.fs.Duration("wait", 5*time.Minute, "add cursor --web: how long to wait for the approval")
	from := c.fs.String("from", "", "capture cursor: cli takes the Cursor CLI's sign-in instead of the desktop's")
	pos, err := parseInterleaved(c, rest)
	if err != nil {
		return 2
	}
	if c.refuseRemote("account "+verb, stderr) {
		return 2
	}
	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether account:", err)
		return 1
	}
	s := accounts.New(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), *wait+2*time.Minute)
	defer cancel()
	arg := func(i int) string {
		if i < len(pos) {
			return pos[i]
		}
		return ""
	}
	usage := func() int { fmt.Fprint(stderr, accountUsage); return 2 }

	var res any
	switch verb {
	case "init":
		var st acctpool.SyncState
		st, err = s.Pool.Init(ctx)
		if err == nil && !*c.asJSON {
			fmt.Fprintln(stdout, "号池已建立。另一台电脑加入：在这台运行 tether account key --file <文件>，把文件带过去，在那台运行 tether account join --file <文件>")
			printSync(stdout, st)
			return 0
		}
		res = st
	case "roster":
		if len(pos) != 1 {
			return usage()
		}
		return accountRoster(ctx, cfg, s.Pool, pos[0], stdout, stderr)
	case "key":
		writeAgentHostNotice(stderr, "account.key", map[string]any{})
		raw, kerr := callNode(cfg, "account.key", map[string]any{})
		if kerr != nil {
			writeApprovalNotice(stderr, kerr)
			return accountOut(verb, nil, kerr, false, stdout, stderr)
		}
		raw, kerr = waitApproval(c, cfg, stdout, stderr, raw, localApprovalFetch(cfg))
		if kerr != nil {
			writeApprovalNotice(stderr, kerr)
			return accountOut(verb, nil, kerr, false, stdout, stderr)
		}
		if p, ok := parsePending(raw); ok {
			if *c.asJSON {
				fmt.Fprintln(stdout, string(raw))
			} else {
				fmt.Fprintf(stdout, "pending_approval %s until %s\n", p.ID, time.UnixMilli(p.Expires).Format("15:04:05"))
			}
			return 0
		}
		var got struct {
			Code string `json:"code"`
		}
		if json.Unmarshal(raw, &got) != nil || got.Code == "" {
			fmt.Fprintln(stderr, "tether account key: unreadable answer from node")
			return 1
		}
		if *file != "" {
			if err := os.WriteFile(*file, []byte(got.Code+"\n"), 0o600); err != nil {
				fmt.Fprintln(stderr, "tether account key:", err)
				return 1
			}
			fmt.Fprintln(stdout, "加入码已写入", *file, "（拿到它就能解开号池、控制你所有电脑；只经自己的通道交给自己的电脑，24 小时内用一次，用完删掉）")
			return 0
		}
		if *c.asJSON {
			fmt.Fprintln(stdout, string(raw))
			return 0
		}
		fmt.Fprintln(stderr, "拿到加入码就能解开号池、控制你所有电脑；只经自己的通道交给自己的电脑，24 小时内用一次：")
		fmt.Fprintln(stdout, got.Code)
		return 0
	case "join":
		text, rerr := readAccountInput(*file, stdin)
		if rerr != nil {
			return accountOut(verb, nil, rerr, false, stdout, stderr)
		}
		var doc acctpool.Doc
		var st acctpool.SyncState
		doc, st, err = s.Pool.Join(ctx, text)
		trusted := ""
		if err == nil {
			if trusted, err = trustIssuer(cfg, text); err != nil {
				err = fmt.Errorf("joined the pool, but the account trust file was not saved: %w", err)
			}
		}
		if err == nil && !*c.asJSON {
			fmt.Fprintf(stdout, "已加入号池：%d 个账号\n", len(doc.Live("")))
			if trusted != "" {
				fmt.Fprintln(stdout, "这台电脑信任发出加入码的电脑", trusted, "；账号名单开着时，它在一分钟内同步后也信任这台")
			} else {
				fmt.Fprintln(stdout, "加入码不带发出它的电脑：账号名单要在已受信任的电脑上运行 tether account computers trust <这台的 ID>")
			}
			printSync(stdout, st)
			return 0
		}
		res = st
	case "add":
		switch arg(0) {
		case acctpool.AppCursor:
			if !*web {
				fmt.Fprintln(stderr, "tether account add cursor: give --web")
				return 2
			}
			res, err = s.CursorWebLogin(ctx, func(u string) error {
				fmt.Fprintln(stderr, "在浏览器里确认登录（浏览器需已登录要加入的 Cursor 账号）。没自动打开就手动打开：")
				fmt.Fprintln(stderr, u)
				_ = cursoracct.OpenBrowser(u)
				return nil
			}, *wait, *note)
		case acctpool.AppKiro:
			text, rerr := readAccountInput(*file, stdin)
			if rerr != nil {
				return accountOut(verb, nil, rerr, false, stdout, stderr)
			}
			res, err = s.AddKiro(ctx, text, acctpool.SourceImport, *note)
		default:
			return usage()
		}
	case "capture":
		if !accounts.KnownApp(arg(0)) {
			return usage()
		}
		switch {
		case *from == "":
			res, err = s.Capture(ctx, arg(0), *note)
		case *from == accounts.TargetCLI && arg(0) == acctpool.AppCursor:
			res, err = s.CaptureCursorCLI(ctx, *note)
		default:
			return usage()
		}
	case "remove":
		if len(pos) != 1 {
			return usage()
		}
		res, err = s.Remove(ctx, *app, pos[0])
	case "check":
		if len(pos) > 1 {
			return usage()
		}
		res, err = s.Check(ctx, arg(0))
	case "sync":
		res, err = s.List(ctx, "")
		if err == nil {
			res = res.(accounts.View).Sync
		}
	}
	return accountOut(verb, res, err, *c.asJSON, stdout, stderr)
}

func accountOut(verb string, res any, err error, asJSON bool, stdout, stderr io.Writer) int {
	if asJSON && res != nil {
		encodeJSON(stdout, res)
	} else if res != nil {
		raw, _ := json.Marshal(res)
		printAccountAnswer(stdout, verb, raw)
	}
	if err != nil {
		fmt.Fprintln(stderr, accountPoolErrText(err))
		return 1
	}
	if sw, ok := res.(accounts.Switched); ok {
		for _, t := range sw.Targets {
			if t.Action == "error" {
				return 1
			}
		}
	}
	return 0
}

func accountPoolErrText(err error) string {
	switch {
	case errors.Is(err, acctpool.ErrNoKey):
		return "这台电脑还没加入号池：第一台运行 tether account init，其他电脑运行 tether account join"
	case errors.Is(err, acctpool.ErrWrongKey):
		return "加入码和号池对不上（不是这个号池的码，或号池已重建）"
	case errors.Is(err, acctpool.ErrBadKeyCode):
		return "没找到加入码（tpk1. 开头）"
	case errors.Is(err, acctpool.ErrPoolExists):
		return "信箱里已经有号池了：在已加入的电脑上运行 tether account key，再在这台 tether account join"
	case errors.Is(err, acctpool.ErrNotFound):
		return "号池里没有这个账号（tether account list 看 id）"
	case errors.Is(err, acctpool.ErrAmbiguous):
		return "匹配到多个账号，给出更长的 id"
	case errors.Is(err, kiroacct.ErrNoAccount), errors.Is(err, kiroacct.ErrCLIMissing), errors.Is(err, kiroacct.ErrBadTarget):
		return accountErrText(err)
	}
	var f *kiroacct.Failure
	if errors.As(err, &f) {
		return accountErrText(err)
	}
	return "tether account: " + err.Error()
}

func printSync(w io.Writer, st acctpool.SyncState) {
	switch {
	case !st.Cloud:
		fmt.Fprintln(w, "同步：未配置信箱，只在本机")
	case st.Online && !st.Dirty:
		fmt.Fprintf(w, "同步：已与信箱一致（版本 %d）\n", st.Rev)
	default:
		msg := "同步：信箱暂不可达，改动留在本机，下次联网时上传"
		if st.Error != "" {
			msg += "（" + st.Error + "）"
		}
		fmt.Fprintln(w, msg)
	}
}

func shortTime(t *time.Time) string {
	if t == nil || t.IsZero() {
		return "-"
	}
	return t.Local().Format("01-02 15:04")
}

func printEntries(w io.Writer, es []acctpool.Summary, active accounts.Active) {
	if len(es) == 0 {
		fmt.Fprintln(w, "（号池为空）")
		return
	}
	for _, e := range es {
		var marks []string
		if e.ID == active.CursorDesktop {
			marks = append(marks, "桌面在用")
		}
		if e.ID == active.CursorCLI {
			marks = append(marks, "CLI在用")
		}
		if e.ID == active.Kiro {
			marks = append(marks, "Kiro在用")
		}
		if e.ID == active.Antigravity {
			marks = append(marks, "在用")
		}
		if e.ID == active.Codex {
			marks = append(marks, "在用")
		}
		email := e.Email
		if email == "" {
			email = "(邮箱未知)"
		}
		plan, status := "", ""
		if e.Health != nil {
			plan, status = e.Health.Plan, e.Health.Status
		}
		line := fmt.Sprintf("%s  %-6s %-32s %-10s %-8s 到期 %s  来自 %s/%s", e.ID, e.App, email, plan, status, shortTime(e.Expires), e.AddedBy, e.Source)
		if e.Note != "" {
			line += "  " + e.Note
		}
		if len(marks) > 0 {
			line += "  [" + strings.Join(marks, "、") + "]"
		}
		fmt.Fprintln(w, line)
	}
}

func printAccountAnswer(w io.Writer, verb string, raw json.RawMessage) {
	switch verb {
	case "list":
		var v accounts.View
		if json.Unmarshal(raw, &v) != nil {
			fmt.Fprintln(w, string(raw))
			return
		}
		printEntries(w, v.Entries, v.Active)
		printSync(w, v.Sync)
	case "switch":
		var v accounts.Switched
		if json.Unmarshal(raw, &v) != nil {
			fmt.Fprintln(w, string(raw))
			return
		}
		email := v.Entry.Email
		if email == "" {
			email = v.Entry.ID
		}
		if email == "" {
			email = "新账号"
		}
		fmt.Fprintf(w, "换到 %s（%s）\n", email, v.Entry.App)
		name := map[string]string{"desktop": "Cursor 桌面", "cli": "CLI", "ide": "Kiro 桌面", "crew": "Kiro Crew", "login": "本机登录"}
		for _, t := range v.Targets {
			n := name[t.Target]
			if t.Target == "cli" && v.Entry.App == acctpool.AppCursor {
				n = "Cursor CLI"
			} else if t.Target == "cli" {
				n = "Kiro CLI"
			}
			line := fmt.Sprintf("  %s：%s", n, t.Action)
			if t.Method != "" {
				line += "（" + map[string]string{"hot": "深链热切换", "cold": "直接写入", "restart": "关闭后写入并重启"}[t.Method] + "）"
			}
			if t.Reason != "" {
				line += " " + t.Reason
			}
			fmt.Fprintln(w, line)
		}
		for _, n := range v.Notes {
			fmt.Fprintln(w, "  注意："+n)
		}
	case "add", "capture":
		var v accounts.Added
		if json.Unmarshal(raw, &v) != nil {
			fmt.Fprintln(w, string(raw))
			return
		}
		fmt.Fprintf(w, "已加入号池 %d 个：\n", len(v.Entries))
		printEntries(w, v.Entries, accounts.Active{})
		printSync(w, v.Sync)
	case "remove":
		var v accounts.Removed
		if json.Unmarshal(raw, &v) == nil {
			fmt.Fprintln(w, "已从号池删除", v.Entry.ID, v.Entry.Email)
			printSync(w, v.Sync)
		}
	case "check":
		var v accounts.Checked
		if json.Unmarshal(raw, &v) == nil {
			printEntries(w, v.Entries, accounts.Active{})
			printSync(w, v.Sync)
		}
	case "sync", "init", "join":
		var st acctpool.SyncState
		if json.Unmarshal(raw, &st) == nil {
			printSync(w, st)
		}
	default:
		fmt.Fprintln(w, string(raw))
	}
}
