package kiro

import (
	"archive/zip"
	"bufio"
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

//go:embed bridge/extension.js bridge/package.json
var bridgeFiles embed.FS

// BridgeID is the bridge extension's id in Kiro.
const BridgeID = "tether.tether-kiro-bridge"

// BridgeProtocol is the handshake the bridge of this build speaks.
const BridgeProtocol = 1

const cliTimeout = 2 * time.Minute

// BridgeConfig is what the installed bridge reads: the node's loopback
// entry and the file holding the key (the key itself is not in the package).
type BridgeConfig struct {
	URL     string `json:"url"`
	KeyFile string `json:"keyFile"`
}

// BridgeVersion is the version of the embedded bridge.
func BridgeVersion() string {
	raw, _ := bridgeFiles.ReadFile("bridge/package.json")
	var p struct {
		Version string `json:"version"`
	}
	_ = json.Unmarshal(raw, &p)
	return p.Version
}

const vsixManifest = `<?xml version="1.0" encoding="utf-8"?>
<PackageManifest Version="2.0.0" xmlns="http://schemas.microsoft.com/developer/vsx-schema/2011" xmlns:d="http://schemas.microsoft.com/developer/vsx-schema-design/2011">
  <Metadata>
    <Identity Language="en-US" Id="tether-kiro-bridge" Version="%s" Publisher="tether" />
    <DisplayName>tether bridge</DisplayName>
    <Description xml:space="preserve">Lets the tether node on this computer see and drive Kiro's agent.</Description>
    <Categories>Other</Categories>
    <Properties>
      <Property Id="Microsoft.VisualStudio.Code.Engine" Value="^1.100.0" />
      <Property Id="Microsoft.VisualStudio.Code.ExtensionKind" Value="ui" />
    </Properties>
  </Metadata>
  <Installation>
    <InstallationTarget Id="Microsoft.VisualStudio.Code"/>
  </Installation>
  <Dependencies/>
  <Assets>
    <Asset Type="Microsoft.VisualStudio.Code.Manifest" Path="extension/package.json" Addressable="true" />
  </Assets>
</PackageManifest>
`

const vsixContentTypes = `<?xml version="1.0" encoding="utf-8"?>
<Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension=".json" ContentType="application/json"/><Default Extension=".js" ContentType="application/javascript"/><Default Extension=".vsixmanifest" ContentType="text/xml"/></Types>
`

// BridgeVSIX packages the bridge for cfg.
func BridgeVSIX(cfg BridgeConfig) ([]byte, error) {
	conf, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return nil, err
	}
	ext, _ := bridgeFiles.ReadFile("bridge/extension.js")
	pkg, _ := bridgeFiles.ReadFile("bridge/package.json")
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, f := range []struct {
		name string
		data []byte
	}{
		{"[Content_Types].xml", []byte(vsixContentTypes)},
		{"extension.vsixmanifest", []byte(fmt.Sprintf(vsixManifest, BridgeVersion()))},
		{"extension/package.json", pkg},
		{"extension/extension.js", ext},
		{"extension/tether.json", conf},
	} {
		w, err := zw.Create(f.name)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ErrNoCLI: no Kiro command line was found.
var ErrNoCLI = errors.New("kiro: no Kiro command line found (set [kiro] executable in node.toml)")

// ErrBatchCLI: on Windows, a command line tether cannot run without cmd.exe.
var ErrBatchCLI = errors.New(`kiro: on Windows [kiro] executable must be bin\kiro.cmd of Kiro's install or an .exe`)

// cliCommand is what runs Kiro's command line exe on goos. On Windows the
// install's bin\kiro.cmd is a batch file, and cmd.exe would read & ^ % in an
// argument as its own syntax: the Kiro.exe and cli.js it starts are run
// directly instead, the way it does (electron: with ELECTRON_RUN_AS_NODE=1).
// exe is resolved the way Windows does (bin\kiro finds bin\kiro.cmd), and
// only an .exe or such a batch file is run.
func cliCommand(goos, exe string) (name string, pre []string, electron bool, err error) {
	if goos != "windows" {
		return exe, nil, false, nil
	}
	if resolved, err := exec.LookPath(exe); err == nil {
		exe = resolved
	}
	switch strings.ToLower(filepath.Ext(exe)) {
	case ".exe":
		return exe, nil, false, nil
	case ".cmd", ".bat":
	default:
		return "", nil, false, ErrBatchCLI
	}
	root := filepath.Dir(filepath.Dir(exe))
	app, js := filepath.Join(root, "Kiro.exe"), filepath.Join(root, "resources", "app", "out", "cli.js")
	for _, f := range []string{app, js} {
		if fi, err := os.Stat(f); err != nil || !fi.Mode().IsRegular() {
			return "", nil, false, ErrBatchCLI
		}
	}
	return app, []string{js}, true, nil
}

// command is Kiro's command line with args.
func (p Paths) command(ctx context.Context, args ...string) (*exec.Cmd, error) {
	if p.Executable == "" {
		return nil, ErrNoCLI
	}
	name, pre, electron, err := cliCommand(runtime.GOOS, p.Executable)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, name, append(pre, args...)...)
	if electron {
		env := []string{}
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			if !strings.EqualFold(k, "ELECTRON_RUN_AS_NODE") && !strings.EqualFold(k, "VSCODE_DEV") {
				env = append(env, kv)
			}
		}
		cmd.Env = append(env, "ELECTRON_RUN_AS_NODE=1")
	}
	// a Kiro it starts may hold the output open: stop waiting once the command line has exited
	cmd.WaitDelay = 2 * time.Second
	return cmd, nil
}

// cli runs Kiro's command line with args and returns what it printed.
func (p Paths) cli(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, cliTimeout)
	defer cancel()
	cmd, err := p.command(ctx, args...)
	if err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) {
		err = nil
	}
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		return "", fmt.Errorf("kiro %s: %v: %s", args[0], err, msg)
	}
	return string(out), nil
}

const openTimeout = 30 * time.Second

// OpenFolder opens dir (an absolute path) in Kiro with its command line,
// starting Kiro when it is not running; a window that has dir open already
// is brought to the front.
func (p Paths) OpenFolder(ctx context.Context, dir string) error {
	if !filepath.IsAbs(dir) {
		return fmt.Errorf("kiro: %q is not an absolute path", dir)
	}
	ctx, cancel := context.WithTimeout(ctx, openTimeout)
	defer cancel()
	cmd, err := p.command(ctx, dir)
	if err != nil {
		return err
	}
	// no pipes: a Kiro it starts would hold them
	cmd.Stdout, cmd.Stderr = nil, nil
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("kiro: opening a folder: %w", err)
	}
	return nil
}

// InstallBridge installs the packaged bridge with Kiro's command line,
// replacing an earlier one.
func (p Paths) InstallBridge(ctx context.Context, vsix string) error {
	_, err := p.cli(ctx, "--install-extension", vsix, "--force")
	return err
}

// UninstallBridge removes the bridge with Kiro's command line.
func (p Paths) UninstallBridge(ctx context.Context) error {
	_, err := p.cli(ctx, "--uninstall-extension", BridgeID)
	return err
}

// BridgeInstalled asks Kiro's command line whether the bridge is installed.
func (p Paths) BridgeInstalled(ctx context.Context) (bool, error) {
	out, err := p.cli(ctx, "--list-extensions")
	if err != nil {
		return false, err
	}
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		if strings.EqualFold(strings.TrimSpace(sc.Text()), BridgeID) {
			return true, nil
		}
	}
	return false, nil
}
