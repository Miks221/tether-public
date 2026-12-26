package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/plugin"
)

const pluginLocalWhy = "plugin status, install, remove, enable, disable and unit run on this computer only"

const pluginUsage = `usage:
  tether plugin list
  tether plugin status <id>
  tether plugin install <dir> [--yes]
  tether plugin remove <id>
  tether plugin enable <id>
  tether plugin disable <id>
  tether plugin unit <id> <unit> on|off
  tether plugin run <id> <action> [--arg k=v ...]
`

func cmdPlugin(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, pluginUsage)
		return 2
	}
	switch args[0] {
	case "list":
		c := newCLIFlags("plugin list", stderr)
		return cliRun("plugin list", c, args[1:], stdout, stderr, noArgs("plugin.list", nil), printPluginList)
	case "run":
		return cmdPluginRun(args[1:], stdout, stderr)
	case "install":
		return cmdPluginInstall(args[1:], stdin, stdout, stderr)
	case "status", "remove", "enable", "disable":
		return cmdPluginAdmin(args[0], args[1:], stdout, stderr)
	case "unit":
		return cmdPluginUnit(args[1:], stdout, stderr)
	default:
		fmt.Fprint(stderr, pluginUsage)
		return 2
	}
}

func cmdPluginInstall(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("plugin install", pluginLocalWhy, stderr)
	yes := c.fs.Bool("yes", false, "install without asking; the permissions and actions were already accepted")
	dir, flagArgs, err := splitPluginInstall(args)
	if err != nil || dir == "" {
		fmt.Fprint(stderr, pluginUsage)
		return 2
	}
	if err := c.fs.Parse(flagArgs); err != nil {
		return 2
	}
	if c.refuseRemote("plugin install", stderr) {
		return 2
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		fmt.Fprintf(stderr, "tether plugin install: %v\n", err)
		return 2
	}
	mf, err := plugin.LoadManifest(abs)
	if err != nil {
		fmt.Fprintf(stderr, "tether plugin install: %v\n", err)
		return 2
	}
	if !*yes {
		printPluginPlan(stdout, mf)
		fmt.Fprint(stdout, "install this plugin? [y/N] ")
		if !confirmLine(stdin) {
			fmt.Fprintln(stderr, "not installed")
			return 2
		}
	}
	return cliExec("plugin install", c, stdout, stderr, func(got []string) (string, any, error) {
		// Flags were parsed above. got is whatever Parse left, which is empty
		// because the directory was not handed to the flag set.
		_ = got
		return "plugin.install", map[string]any{"dir": abs}, nil
	}, func(w io.Writer, res json.RawMessage) {
		var s plugin.Summary
		if json.Unmarshal(res, &s) == nil && s.ID != "" {
			fmt.Fprintf(w, "installed %s %s\n", s.ID, s.Version)
			return
		}
		fmt.Fprintln(w, "installed")
	})
}

func cmdPluginAdmin(verb string, args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("plugin "+verb, pluginLocalWhy, stderr)
	build := func(rest []string) (string, any, error) {
		if len(rest) == 0 {
			return "", nil, fmt.Errorf("usage: tether plugin %s <id>", verb)
		}
		id := rest[0]
		if err := c.fs.Parse(rest[1:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		return "plugin." + verb, map[string]any{"id": id}, nil
	}
	text := func(w io.Writer, res json.RawMessage) {
		if verb == "remove" {
			var body struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(res, &body)
			if body.ID == "" {
				fmt.Fprintln(w, "removed")
				return
			}
			fmt.Fprintf(w, "removed %s\n", body.ID)
			return
		}
		printPluginStatus(w, res)
	}
	return cliRun("plugin "+verb, c, args, stdout, stderr, build, text)
}

func cmdPluginUnit(args []string, stdout, stderr io.Writer) int {
	c := newLocalCLIFlags("plugin unit", pluginLocalWhy, stderr)
	return cliRun("plugin unit", c, args, stdout, stderr, func(rest []string) (string, any, error) {
		if len(rest) != 3 || (rest[2] != "on" && rest[2] != "off") {
			return "", nil, errors.New("usage: tether plugin unit <id> <unit> on|off")
		}
		return "plugin.unit", map[string]any{"id": rest[0], "unit": rest[1], "enabled": rest[2] == "on"}, nil
	}, printPluginUnit)
}

func cmdPluginRun(args []string, stdout, stderr io.Writer) int {
	c := newCLIFlags("plugin run", stderr)
	var kvs stringList
	c.fs.Var(&kvs, "arg", "action argument as k=v (repeatable)")
	return cliRun("plugin run", c, args, stdout, stderr, func(rest []string) (string, any, error) {
		if len(rest) < 2 {
			return "", nil, errors.New("usage: tether plugin run <id> <action>")
		}
		id, action := rest[0], rest[1]
		if err := c.fs.Parse(rest[2:]); err != nil {
			return "", nil, err
		}
		if len(c.fs.Args()) > 0 {
			return "", nil, fmt.Errorf("unexpected argument %q", c.fs.Args()[0])
		}
		name := "plugin." + id + "." + action
		if !capability.IsDynamic(capability.Action(name)) {
			return "", nil, errors.New("usage: tether plugin run <id> <action>")
		}
		obj := map[string]any{}
		for _, kv := range kvs {
			k, v, ok := strings.Cut(kv, "=")
			if !ok || k == "" {
				return "", nil, fmt.Errorf("--arg %q must be k=v", kv)
			}
			if _, exists := obj[k]; exists {
				return "", nil, fmt.Errorf("argument %q is repeated", k)
			}
			obj[k] = v
		}
		return name, obj, nil
	}, printPluginResult)
}

type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(v string) error {
	*s = append(*s, v)
	return nil
}

// splitPluginInstall allows --yes and --config on either side of the directory.
func splitPluginInstall(args []string) (dir string, flags []string, err error) {
	takesValue := map[string]bool{"--config": true, "--node": true, "--relay": true, "--node-id": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			return "", nil, errors.New("usage")
		}
		if strings.HasPrefix(a, "-") {
			flags = append(flags, a)
			name, _, cut := strings.Cut(a, "=")
			if !cut && takesValue[name] {
				if i+1 >= len(args) {
					return "", nil, errors.New("usage")
				}
				i++
				flags = append(flags, args[i])
			}
			continue
		}
		if dir != "" {
			return "", nil, errors.New("usage")
		}
		dir = a
	}
	return dir, flags, nil
}

func printPluginPlan(w io.Writer, mf plugin.Manifest) {
	fmt.Fprintf(w, "%s %s (%s)\n", mf.ID, mf.Version, mf.Name)
	if len(mf.Permissions) == 0 {
		fmt.Fprintln(w, "permissions: (none)")
	} else {
		fmt.Fprintf(w, "permissions: %s\n", strings.Join(mf.Permissions, ", "))
	}
	if len(mf.Requires.Capabilities) > 0 {
		fmt.Fprintf(w, "capabilities: %s\n", strings.Join(mf.Requires.Capabilities, ", "))
	}
	fmt.Fprintln(w, "actions:")
	for _, a := range mf.Actions {
		fmt.Fprintf(w, "  %s\t%s\t%s\n", a.Name, a.Risk, a.Title)
	}
}

func confirmLine(r io.Reader) bool {
	sc := bufio.NewScanner(r)
	if !sc.Scan() {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(sc.Text())) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

func printPluginList(w io.Writer, res json.RawMessage) {
	var list plugin.ListResult
	if json.Unmarshal(res, &list) != nil {
		fmt.Fprintln(w, string(res))
		return
	}
	if len(list.Plugins) == 0 {
		fmt.Fprintln(w, "no plugins")
		return
	}
	for _, p := range list.Plugins {
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\n", p.ID, p.Version, p.Mode, p.Status, p.Name)
		for _, a := range p.Actions {
			grant := "not granted"
			if a.Granted {
				grant = "granted"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", a.Name, a.Risk, grant, a.Title)
		}
	}
}

func printPluginStatus(w io.Writer, res json.RawMessage) {
	var s plugin.Summary
	if json.Unmarshal(res, &s) != nil || s.ID == "" {
		fmt.Fprintln(w, string(res))
		return
	}
	fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", s.ID, s.Version, s.Mode, s.Status)
	if s.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", s.Reason)
	}
	if s.Hash != "" {
		fmt.Fprintf(w, "hash: %s\n", s.Hash)
	}
	if len(s.Permissions) == 0 {
		fmt.Fprintln(w, "permissions: (none)")
	} else {
		fmt.Fprintf(w, "permissions: %s\n", strings.Join(s.Permissions, ", "))
	}
	for _, c := range s.Capabilities {
		fmt.Fprintf(w, "capability: %s\t%s\n", c.Name, c.State)
	}
	for _, a := range s.Actions {
		fmt.Fprintf(w, "  %s\t%s\t%s\n", a.Name, a.Risk, a.Title)
	}
	if len(s.Units) > 0 {
		fmt.Fprintln(w, "units:")
		for _, u := range s.Units {
			on := "off"
			if u.Enabled {
				on = "on"
			}
			applied := "not applied"
			if u.Applied {
				applied = "applied"
			}
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\n", u.Unit, on, applied, u.Needs)
			if u.Reason != "" {
				fmt.Fprintf(w, "    reason: %s\n", u.Reason)
			}
		}
	}
}

func printPluginUnit(w io.Writer, res json.RawMessage) {
	var body plugin.PatchSetResult
	if json.Unmarshal(res, &body) != nil || body.Unit == "" {
		fmt.Fprintln(w, strings.TrimSpace(string(res)))
		return
	}
	on := "off"
	if body.Enabled {
		on = "on"
	}
	fmt.Fprintf(w, "%s %s applied=%t needs=%s\n", body.Unit, on, body.Applied, body.Needs)
	if body.Reason != "" {
		fmt.Fprintf(w, "reason: %s\n", body.Reason)
	}
}

func printPluginResult(w io.Writer, res json.RawMessage) {
	var job struct {
		Job     string `json:"job"`
		Running bool   `json:"running"`
		Message string `json:"message"`
	}
	if json.Unmarshal(res, &job) == nil && job.Running && job.Job != "" {
		fmt.Fprintf(w, "running as %s\n", job.Job)
		return
	}
	// A plugin's answer is a sentence, a few named values, a table, or any
	// mix of the three (pluginsdk.Result). Anything else is shown as it came.
	var body struct {
		Fields  map[string]any   `json:"fields"`
		Columns []string         `json:"columns"`
		Rows    []map[string]any `json:"rows"`
	}
	_ = json.Unmarshal(res, &body)
	if job.Message == "" && len(body.Fields) == 0 && len(body.Rows) == 0 {
		fmt.Fprintln(w, strings.TrimSpace(string(res)))
		return
	}
	if job.Message != "" {
		fmt.Fprintln(w, pluginCell(job.Message))
	}
	if len(body.Fields) > 0 {
		keys := make([]string, 0, len(body.Fields))
		for k := range body.Fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(w, "  %s: %s\n", pluginCell(k), pluginCell(body.Fields[k]))
		}
	}
	if len(body.Rows) == 0 {
		return
	}
	cols := body.Columns
	if len(cols) == 0 {
		seen := map[string]bool{}
		for _, row := range body.Rows {
			for k := range row {
				if !seen[k] {
					seen[k] = true
					cols = append(cols, k)
				}
			}
		}
		sort.Strings(cols)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	head := make([]string, len(cols))
	for i, c := range cols {
		head[i] = pluginCell(c)
	}
	fmt.Fprintln(tw, strings.Join(head, "\t"))
	for _, row := range body.Rows {
		cells := make([]string, len(cols))
		for i, c := range cols {
			cells[i] = pluginCell(row[c])
		}
		fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
}

// pluginCell is one value of a plugin's answer as the terminal shows it: on
// one line, without control characters (a plugin does not get to move the
// cursor or recolour the terminal), nothing for a missing value.
func pluginCell(v any) string {
	var s string
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		s = x
	default:
		raw, err := json.Marshal(x)
		if err != nil {
			return ""
		}
		s = string(raw)
	}
	return strings.Map(func(r rune) rune {
		if r < 32 || r == 127 || r >= 0x80 && r < 0xa0 {
			return ' '
		}
		return r
	}, s)
}
