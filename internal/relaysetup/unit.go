package relaysetup

import (
	"fmt"
	"strings"
)

// relayUnitPath is the systemd unit setup writes. It is not the cloudflared
// unit a machine may already have; that one is never opened.
const relayUnitPath = "/etc/systemd/system/tether-relay.service"

const cloudflaredUnitPath = "/etc/systemd/system/tether-cloudflared.service"

// relayServiceUnit is the hardened unit already used for the relay. The
// process is the tether user, can listen only on localhost, and cannot
// gain privileges. The text is the deployed unit; do not reflow it.
const relayServiceUnit = `[Unit]
Description=tether relay
After=network.target

[Service]
Type=simple
User=tether
Group=tether
ExecStart=/opt/tether/current/tether relay --config /etc/tether/relay.toml
Restart=on-failure
RestartSec=2
RuntimeDirectory=tether
RuntimeDirectoryMode=0750
UMask=0077

NoNewPrivileges=yes
ProtectSystem=strict
ProtectHome=yes
PrivateTmp=yes
PrivateDevices=yes
ProtectKernelTunables=yes
ProtectKernelModules=yes
ProtectKernelLogs=yes
ProtectControlGroups=yes
ProtectClock=yes
ProtectHostname=yes
ProtectProc=invisible
ProcSubset=pid
RestrictNamespaces=yes
RestrictRealtime=yes
RestrictSUIDSGID=yes
LockPersonality=yes
MemoryDenyWriteExecute=yes
RemoveIPC=yes
CapabilityBoundingSet=
AmbientCapabilities=
SystemCallArchitectures=native
SystemCallFilter=@system-service
SystemCallErrorNumber=EPERM
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
IPAddressDeny=any
IPAddressAllow=localhost

MemoryMax=256M
TasksMax=64
LogRateLimitIntervalSec=30
LogRateLimitBurst=200

[Install]
WantedBy=multi-user.target
`

// cloudflaredUnit is tether's own tunnel service. A token tunnel passes
// the token only through EnvironmentFile — systemd reads that as root,
// before DynamicUser — and never on ExecStart. A locally managed tunnel
// has no User= line so it can read credentials under /root/.cloudflared.
// configFile, when set, is the only config cloudflared opens.
func cloudflaredUnit(exe, envFile, configFile string) (string, error) {
	if err := safeAbs(exe); err != nil {
		return "", err
	}
	if envFile == "" && configFile == "" {
		return "", fmt.Errorf("cloudflared unit has no configuration")
	}
	if envFile != "" {
		if err := safeAbs(envFile); err != nil {
			return "", err
		}
	}
	if configFile != "" {
		if err := safeAbs(configFile); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	b.WriteString("[Unit]\n")
	b.WriteString("Description=tether cloudflared\n")
	b.WriteString("After=network-online.target\n")
	b.WriteString("Wants=network-online.target\n")
	b.WriteString("\n")
	b.WriteString("[Service]\n")
	b.WriteString("Type=simple\n")
	if envFile != "" {
		b.WriteString("DynamicUser=yes\n")
		fmt.Fprintf(&b, "EnvironmentFile=%s\n", envFile)
	}
	if configFile != "" {
		fmt.Fprintf(&b, "ExecStart=%s --no-autoupdate --config %s tunnel run\n", exe, configFile)
	} else {
		fmt.Fprintf(&b, "ExecStart=%s --no-autoupdate tunnel run\n", exe)
	}
	b.WriteString("Restart=on-failure\n")
	b.WriteString("RestartSec=5\n")
	b.WriteString("NoNewPrivileges=yes\n")
	b.WriteString("ProtectSystem=strict\n")
	if envFile != "" {
		b.WriteString("ProtectHome=yes\n")
	} else {
		// /root/.cloudflared is outside /home; ProtectHome=yes would hide it.
		b.WriteString("ProtectHome=read-only\n")
	}
	b.WriteString("PrivateTmp=yes\n")
	b.WriteString("ProtectKernelTunables=yes\n")
	b.WriteString("ProtectKernelModules=yes\n")
	b.WriteString("ProtectControlGroups=yes\n")
	b.WriteString("RestrictNamespaces=yes\n")
	b.WriteString("LockPersonality=yes\n")
	b.WriteString("CapabilityBoundingSet=\n")
	b.WriteString("RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX\n")
	b.WriteString("\n")
	b.WriteString("[Install]\n")
	b.WriteString("WantedBy=multi-user.target\n")
	return b.String(), nil
}

// tokenCloudflaredYML has no ingress. The tunnel token supplies the routes;
// the file exists so cloudflared does not open another config.
func tokenCloudflaredYML() string {
	return "# tether: routes for this tunnel come from the token\n"
}

func cloudflaredYML(id, cred, host string, port int) string {
	return fmt.Sprintf("tunnel: %s\ncredentials-file: %s\ningress:\n  - hostname: %s\n    service: http://127.0.0.1:%d\n  - service: http_status:404\n", id, cred, host, port)
}

func relayTOML(host string, port int) []byte {
	return []byte(fmt.Sprintf("listen = \"127.0.0.1:%d\"\nadmin = \"127.0.0.1:7431\"\nhost = %q\nnodes = \"/etc/tether/relay-nodes\"\n", port, host))
}
