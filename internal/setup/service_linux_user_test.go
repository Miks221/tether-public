package setup

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type linuxServiceRunner struct {
	commands []string
	ready    bool
	fail     string
}

func (runner *linuxServiceRunner) Run(name string, args ...string) (string, error) {
	command := name + " " + strings.Join(args, " ")
	runner.commands = append(runner.commands, command)
	if runner.fail != "" && strings.Contains(command, runner.fail) {
		return "", errors.New("service failure")
	}
	if len(args) > 1 {
		switch args[1] {
		case "start", "restart":
			runner.ready = true
		case "is-enabled":
			if runner.ready {
				return "enabled\n", nil
			}
			return "disabled\n", errors.New("disabled")
		case "is-active":
			if runner.ready {
				return "active\n", nil
			}
			return "inactive\n", errors.New("inactive")
		}
	}
	return "", nil
}

func TestLinuxUserServiceLifecycle(tester *testing.T) {
	directory := tester.TempDir()
	runner := &linuxServiceRunner{}
	service := Service{GOOS: "linux", UID: "1000", Exe: "/home/user/bin/tether", ConfigPath: "/home/user/config/node.toml", UnitPath: filepath.Join(directory, "user", systemdUnit), Runner: runner}
	plan, err := service.Plan()
	if err != nil || plan.Ready || plan.Unsupported {
		tester.Fatalf("plan %+v error %v", plan, err)
	}
	if err := service.Apply(); err != nil {
		tester.Fatal(err)
	}
	info, err := os.Stat(service.UnitPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		tester.Fatalf("unit permissions %v error %v", info, err)
	}
	plan, err = service.Plan()
	if err != nil || !plan.Ready {
		tester.Fatalf("installed plan %+v error %v", plan, err)
	}
	runner.commands = nil
	if err := service.Apply(); err != nil {
		tester.Fatal(err)
	}
	for _, command := range runner.commands {
		if strings.Contains(command, "restart") || strings.Contains(command, "daemon-reload") {
			tester.Fatalf("repeated setup changed service: %s", command)
		}
	}
	runner.ready = false
	if err := service.Apply(); err != nil || !runner.ready {
		tester.Fatalf("restart stopped service: %v", err)
	}
}

func TestLinuxUserServiceRejectsUnsafeEnvironment(tester *testing.T) {
	for _, failure := range []string{"root", "manager", "symlink"} {
		tester.Run(failure, func(tester *testing.T) {
			directory := tester.TempDir()
			runner := &linuxServiceRunner{}
			service := Service{GOOS: "linux", UID: "1000", Exe: "/usr/bin/tether", ConfigPath: "/home/user/node.toml", UnitPath: filepath.Join(directory, systemdUnit), Runner: runner}
			switch failure {
			case "root":
				service.UID = "0"
			case "manager":
				runner.fail = "show-environment"
			case "symlink":
				if err := os.Symlink(filepath.Join(directory, "missing"), service.UnitPath); err != nil {
					tester.Fatal(err)
				}
			}
			if err := service.Apply(); err == nil {
				tester.Fatal("unsafe service install succeeded")
			}
			for _, command := range runner.commands {
				if strings.Contains(command, "restart") || strings.Contains(command, "enable ") || strings.Contains(command, "daemon-reload") {
					tester.Fatalf("changed service: %s", command)
				}
			}
		})
	}
}
