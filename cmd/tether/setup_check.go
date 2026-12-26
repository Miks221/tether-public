package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/relaysetup"
	"github.com/Miks221/tether-public/internal/setup"
)

type setupCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

func cmdSetupCheck(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("setup check", flag.ContinueOnError)
	flags.SetOutput(stderr)
	server := flags.Bool("relay", false, "check the local relay server instead of this computer")
	jsonOutput := flags.Bool("json", false, "print machine-readable checks")
	configPath := flags.String("config", "", "configuration file to check")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 {
		return 2
	}
	checks := []setupCheck{}
	if *server {
		path := *configPath
		if path == "" {
			path = config.DefaultRelayPath
		}
		for _, item := range relaysetup.Check(path) {
			checks = append(checks, setupCheck{Name: item.Name, OK: item.OK, Detail: item.Detail})
		}
	} else {
		checks = checkNodeSetup(*configPath)
	}
	ready := true
	for _, check := range checks {
		ready = ready && check.OK
	}
	if *jsonOutput {
		if err := json.NewEncoder(stdout).Encode(struct {
			Ready  bool         `json:"ready"`
			Checks []setupCheck `json:"checks"`
		}{ready, checks}); err != nil {
			return 1
		}
	} else {
		for _, check := range checks {
			status := "OK"
			if !check.OK {
				status = "待处理"
			}
			fmt.Fprintf(stdout, "[%s] %s · %s\n", status, check.Name, check.Detail)
		}
		if ready {
			fmt.Fprintln(stdout, "安装检查通过。")
		} else {
			fmt.Fprintln(stdout, "检查未通过；未修改任何配置或服务。")
		}
	}
	if !ready {
		return 1
	}
	return 0
}

func checkNodeSetup(configFlag string) []setupCheck {
	checks := []setupCheck{}
	cfg, path, missing, err := loadConfig(configFlag)
	if err != nil || missing {
		return []setupCheck{{Name: "配置", Detail: "配置缺失或不可读；运行 tether setup --relay wss://你的中继域名"}}
	}
	checks = append(checks, setupCheck{Name: "配置", OK: true, Detail: path})
	_, err = identity.Load(cfg.IdentityPath())
	checks = append(checks, setupCheck{Name: "本机身份", OK: err == nil, Detail: checkDetail(err == nil, "独立身份可用", "身份缺失或不可读；重新运行 tether setup，已有身份不会被覆盖")})
	service, err := serviceFor(cfg, path)
	serviceReady := false
	if err == nil {
		plan, planErr := service.Plan()
		serviceReady = planErr == nil && plan.Ready
	}
	checks = append(checks, setupCheck{Name: "开机服务", OK: serviceReady, Detail: checkDetail(serviceReady, "已安装并运行", "运行 tether daemon install；Linux 请使用普通用户的 systemd 会话")})
	raw, err := localNodeWithin(cfg, "cursor.status", map[string]any{}, 5*time.Second)
	checks = append(checks, setupCheck{Name: "设备服务", OK: err == nil, Detail: checkDetail(err == nil, "本地接口可达", "检查 tether daemon 服务及日志")})
	var status struct {
		Relay struct {
			Connected bool   `json:"connected"`
			URL       string `json:"url"`
		} `json:"relay"`
	}
	connected := err == nil && json.Unmarshal(raw, &status) == nil && strings.TrimSpace(cfg.Relay.URL) != "" && (setup.RelayState{Connected: status.Relay.Connected, URL: status.Relay.URL}).Matches(cfg.Relay.URL)
	checks = append(checks, setupCheck{Name: "中继连接", OK: connected, Detail: checkDetail(connected, "已连接到配置的中继", "确认中继地址、服务器 allow 名单及服务日志；运行 tether setup 重试")})
	if setupGOOS == "linux" {
		linger, lingerErr := setupRunner.Run("loginctl", "show-user", setupUID(), "--property=Linger", "--value")
		enabled := lingerErr == nil && strings.TrimSpace(linger) == "yes"
		checks = append(checks, setupCheck{Name: "退出登录后运行", OK: enabled, Detail: checkDetail(enabled, "用户常驻已开启", "仅在登录期间运行；需要后台常驻时执行 sudo loginctl enable-linger 当前用户名")})
	}
	return checks
}

func checkDetail(ok bool, ready, pending string) string {
	if ok {
		return ready
	}
	return pending
}

var setupRelayRun = relaysetup.Run

func setupPromptHost(stdin io.Reader, stdout io.Writer) (string, error) {
	if !setupTerm(stdin) {
		return "", fmt.Errorf("--host is required without an interactive terminal")
	}
	fmt.Fprint(stdout, "中继域名（例如 relay.example.com）：")
	var value strings.Builder
	buffer := make([]byte, 1)
	for value.Len() < 254 {
		count, err := stdin.Read(buffer)
		if count == 1 {
			if buffer[0] == '\n' {
				return strings.TrimSpace(value.String()), nil
			}
			value.WriteByte(buffer[0])
		}
		if err != nil {
			return "", fmt.Errorf("read relay host: %w", err)
		}
	}
	return "", fmt.Errorf("relay host is too long")
}

func setupRelaySSH(host, line string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return setupSSHCommand(ctx, host, line)
}

var setupSSHCommand = func(ctx context.Context, host, line string) error {
	return runSetupSSH(ctx, host, line, os.Stdin, os.Stdout, os.Stderr)
}
