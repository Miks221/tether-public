package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
)

const executionUsage = `usage: tether execution status | tether execution HOST MODE [--confirm]
  claude       manual | plan | acceptEdits | dontAsk (Tether turns)
  codex        standard | network | auto | full    (managed turns)
  cursor       native | ask | sandbox | full      (new Molten conversations)
  kiro         native | manual | files | auto     (new conversations)
  dsh          native | workspace | full          (new conversations)
  antigravity  native | ask | sandbox | auto | eager (terminal preference)
Full and eager require --confirm. Authorized senders can run commands unattended.
Cursor, Kiro and DSH session permissions also apply to shared senders.`

func cmdExecution(args []string, stdout, stderr io.Writer) int {
	flags := newLocalCLIFlags("execution", "execution settings are local to this computer", stderr)
	confirm := flags.fs.Bool("confirm", false, "allow unattended commands from authorized senders")
	var positionals []string
	for len(args) > 0 {
		if err := flags.fs.Parse(args); err != nil {
			return 2
		}
		args = flags.fs.Args()
		if len(args) > 0 {
			positionals = append(positionals, args[0])
			args = args[1:]
		}
	}
	return cliExec("execution", flags, stdout, stderr, func([]string) (string, any, error) {
		if len(positionals) == 1 && positionals[0] == "status" && !*confirm {
			return "execution.get", nil, nil
		}
		if len(positionals) != 2 {
			return "", nil, errors.New(executionUsage)
		}
		return "execution.set", map[string]any{"host": positionals[0], "mode": positionals[1], "confirm": *confirm}, nil
	}, func(out io.Writer, result json.RawMessage) {
		var modes map[string]string
		if json.Unmarshal(result, &modes) != nil {
			return
		}
		for _, host := range []string{"cursor", "codex", "kiro", "dsh", "antigravity", "claude"} {
			if mode, ok := modes[host]; ok {
				fmt.Fprintf(out, "%s: %s\n", host, printable(mode))
			}
		}
	})
}
