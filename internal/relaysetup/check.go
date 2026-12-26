package relaysetup

import (
	"context"
	"strings"

	"github.com/Miks221/tether-public/internal/config"
)

type CheckResult struct {
	Name   string
	OK     bool
	Detail string
}

func Check(path string) []CheckResult {
	return checkWith(path, (Options{}).normalize())
}

func checkWith(path string, options Options) []CheckResult {
	cfg, err := config.LoadRelay(path)
	if err != nil {
		return []CheckResult{{Name: "中继配置", Detail: "配置缺失或无权读取；使用 sudo tether setup check --relay"}}
	}
	checks := []CheckResult{{Name: "中继配置", OK: true, Detail: path}}
	ctx := context.Background()
	result, err := options.Runner.Run(ctx, Command{Path: "systemctl", Args: []string{"is-active", "tether-relay"}})
	active := err == nil && strings.TrimSpace(result.Stdout) == "active"
	detail := "服务运行中"
	if !active {
		detail = "服务未运行；查看 systemctl status tether-relay"
	}
	checks = append(checks, CheckResult{Name: "中继服务", OK: active, Detail: detail})
	status, err := options.Get(ctx, "http://"+cfg.Admin+"/healthz")
	healthy := err == nil && status == 200
	detail = "本地健康检查通过"
	if !healthy {
		detail = "本地接口不可达；查看 journalctl -u tether-relay"
	}
	checks = append(checks, CheckResult{Name: "本地接口", OK: healthy, Detail: detail})
	status, err = options.Get(ctx, "https://"+cfg.Host+"/")
	healthy = err == nil && status == 200
	detail = "HTTPS 页面可达；最终连接仍需设备端配对验证"
	if !healthy {
		detail = "检查 DNS、HTTPS 反代或 Cloudflare Tunnel 的域名路由"
	}
	checks = append(checks, CheckResult{Name: "公网入口", OK: healthy, Detail: detail})
	return checks
}
