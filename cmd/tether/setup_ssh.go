package main

import (
	"context"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strings"
)

var setupSSHHost = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@:\[\]-]{0,252}$`)

func runSetupSSH(ctx context.Context, host, line string, stdin io.Reader, stdout, stderr io.Writer) error {
	if !setupSSHHost.MatchString(host) {
		return fmt.Errorf("--relay-ssh must be an SSH hostname or user@host")
	}
	command := exec.CommandContext(ctx, "ssh", "-T", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes", "-o", "ConnectTimeout=10", "--", host,
		"sudo -n /usr/local/bin/tether relay allow -- "+posixQuote(line))
	command.Stdin, command.Stdout, command.Stderr = stdin, stdout, stderr
	if err := command.Run(); err != nil {
		return fmt.Errorf("relay registration over SSH failed; verify SSH login, known_hosts and sudo access, or run the printed allow command on the server")
	}
	return nil
}

func normalizeSetupRelay(raw string) string {
	value := strings.TrimSpace(raw)
	if strings.HasPrefix(value, "https://") {
		value = "wss://" + strings.TrimPrefix(value, "https://")
	} else if !strings.Contains(value, "://") && value != "" {
		value = "wss://" + value
	}
	return strings.TrimSuffix(value, "/")
}
