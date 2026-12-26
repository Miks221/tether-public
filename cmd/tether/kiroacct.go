package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/kiroacct"
)

const kiroAccountUsage = `usage:
  tether kiro account parse  [--file F] [--json]
  tether kiro account switch [--file F] [--pick N] [--targets ide,cli,crew] [--json]
  tether kiro account status [--json]
  tether kiro account undo   [--json]

Switches the Kiro account on this computer from an account export you hand
over. parse and switch read the account JSON from --file or stdin (never a
command-line argument), accepting a lone object, an array, or JSON mixed
into other text. switch refreshes and verifies the account before writing
the Kiro desktop app, the Kiro CLI and (following the CLI) Kiro Crew; it
backs up what it replaces so undo can put it back. Tokens never appear in
the output. These commands run on this computer only.
`

func cmdKiroAccount(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, kiroAccountUsage)
		return 2
	}
	verb, rest := args[0], args[1:]
	switch verb {
	case "parse", "switch", "status", "undo":
	default:
		fmt.Fprint(stderr, kiroAccountUsage)
		return 2
	}
	c := newLocalCLIFlags("kiro account "+verb, "Kiro accounts are switched on their own computer only, never remotely", stderr)
	var file, targets string
	var pick int
	if verb == "parse" || verb == "switch" {
		c.fs.StringVar(&file, "file", "", "read the account(s) from this file instead of stdin")
	}
	if verb == "switch" {
		c.fs.IntVar(&pick, "pick", 0, "which account when several are given (1-based)")
		c.fs.StringVar(&targets, "targets", "", "comma list of ide,cli,crew (default: all)")
	}
	if err := c.fs.Parse(rest); err != nil {
		return 2
	}
	if c.refuseRemote("kiro account "+verb, stderr) {
		return 2
	}
	if len(c.fs.Args()) != 0 {
		fmt.Fprint(stderr, kiroAccountUsage)
		return 2
	}

	cfg, _, _, err := loadConfig(*c.cfg)
	if err != nil {
		fmt.Fprintln(stderr, "tether kiro account:", err)
		return 1
	}
	s := kiroacct.DefaultStores(cfg)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	switch verb {
	case "status":
		rep := s.Status(ctx)
		if *c.asJSON {
			return encodeJSON(stdout, rep)
		}
		printAccountStatus(stdout, rep)
		return 0
	case "undo":
		res, err := s.Undo(ctx)
		if err != nil {
			if errors.Is(err, kiroacct.ErrNoBackup) {
				fmt.Fprintln(stdout, "没有可撤回的换号记录")
				return 1
			}
			fmt.Fprintln(stderr, "tether kiro account undo:", err)
			return 1
		}
		if *c.asJSON {
			return encodeJSON(stdout, res)
		}
		fmt.Fprintln(stdout, "已撤回到上一个号")
		printTargets(stdout, res.Targets)
		return 0
	}

	// parse and switch read the account text
	text, err := readAccountInput(file, stdin)
	if err != nil {
		fmt.Fprintln(stderr, "tether kiro account "+verb+":", err)
		return 1
	}
	if verb == "parse" {
		sums, err := s.Parse(text)
		if err != nil {
			fmt.Fprintln(stderr, accountErrText(err))
			return 1
		}
		if *c.asJSON {
			return encodeJSON(stdout, sums)
		}
		for _, a := range sums {
			fmt.Fprintf(stdout, "%d) %s %s %s\n", a.Index, a.Kind, a.Provider, a.Email)
		}
		return 0
	}

	var tgts []string
	for _, t := range strings.Split(targets, ",") {
		if t = strings.TrimSpace(t); t != "" {
			tgts = append(tgts, t)
		}
	}
	res, err := s.Switch(ctx, kiroacct.Options{Text: text, Pick: pick, Targets: tgts})
	if *c.asJSON {
		code := encodeJSON(stdout, res)
		if err != nil {
			fmt.Fprintln(stderr, accountErrText(err))
			return 1
		}
		return code
	}
	if res.Account.Provider != "" {
		email := res.Email
		if email == "" {
			email = "(邮箱未知)"
		}
		fmt.Fprintf(stdout, "账号：%s（%s）\n", email, res.Account.Provider)
		if res.Verified && (res.Subscription != "" || res.Usage != "") {
			fmt.Fprintf(stdout, "套餐 %s，用量 %s\n", res.Subscription, res.Usage)
		}
		printTargets(stdout, res.Targets)
		if res.Backup != "" {
			fmt.Fprintf(stdout, "备份：%s\n", res.Backup)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, accountErrText(err))
		return 1
	}
	return 0
}

func readAccountInput(file string, stdin io.Reader) (string, error) {
	var b []byte
	var err error
	if file != "" {
		b, err = os.ReadFile(file)
	} else {
		b, err = io.ReadAll(io.LimitReader(stdin, 8<<20))
	}
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(string(b)) == "" {
		return "", errors.New("没有输入（给 --file，或把账号 JSON 从 stdin 传入）")
	}
	return string(b), nil
}

func printTargets(w io.Writer, targets []kiroacct.TargetResult) {
	name := map[string]string{"ide": "Kiro 桌面", "cli": "Kiro CLI", "crew": "Kiro Crew"}
	for _, t := range targets {
		line := fmt.Sprintf("  %s：%s", name[t.Target], t.Action)
		if t.Reason != "" {
			line += " (" + t.Reason + ")"
		}
		fmt.Fprintln(w, line)
	}
}

func printAccountStatus(w io.Writer, rep kiroacct.StatusReport) {
	show := func(label string, v kiroacct.IdentityView) {
		if !v.Present {
			fmt.Fprintf(w, "%s：未登录\n", label)
			return
		}
		exp := ""
		if v.Expires != nil {
			exp = "，令牌到期 " + v.Expires.Local().Format("2006-01-02 15:04")
		}
		fmt.Fprintf(w, "%s：%s %s%s\n", label, v.Kind, v.Provider, exp)
	}
	show("Kiro 桌面", rep.IDE)
	show("Kiro CLI", rep.CLI)
	fmt.Fprintf(w, "两边同账号：%s\n", map[bool]string{true: "是", false: "否"}[rep.SameAccount])
	crew := map[string]string{"follows_cli": "跟随 CLI", "own_login": "自有登录", "not_installed": "未安装"}[rep.Crew]
	fmt.Fprintf(w, "Kiro Crew：%s\n", crew)
	if rep.LastSwitch != nil {
		fmt.Fprintf(w, "最近换号：%s 于 %s\n", rep.LastSwitch.Email, rep.LastSwitch.At.Local().Format("2006-01-02 15:04"))
	}
}

func accountErrText(err error) string {
	var f *kiroacct.Failure
	switch {
	case errors.Is(err, kiroacct.ErrNoAccount):
		return "没有找到账号（需要含 refreshToken 的 JSON）"
	case errors.Is(err, kiroacct.ErrAmbiguous):
		return "有多个账号，用 --pick N 选一个"
	case errors.Is(err, kiroacct.ErrPick):
		return "没有这个序号的账号"
	case errors.Is(err, kiroacct.ErrBadTarget):
		return "target 只能是 ide、cli、crew"
	case errors.Is(err, kiroacct.ErrCLIMissing):
		return "kiro-cli 还没初始化，先运行一次 kiro-cli（没有改动任何登录）"
	case errors.As(err, &f):
		return "换号前失败：" + string(f.Reason)
	default:
		return "tether kiro account: " + err.Error()
	}
}

func encodeJSON(w io.Writer, v any) int {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	if enc.Encode(v) != nil {
		return 1
	}
	return 0
}
