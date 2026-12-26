// Command tether is the single binary: the role is chosen by the first
// argument (node, daemon, relay, hook, cursor, or a CLI client verb).
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/Miks221/tether-public/internal/capability"
	"github.com/Miks221/tether-public/internal/config"
	"github.com/Miks221/tether-public/internal/identity"
	"github.com/Miks221/tether-public/internal/plugin"
	"github.com/Miks221/tether-public/internal/protocol"
	"github.com/Miks221/tether-public/internal/update"
)

// version is set by the build (-ldflags "-X main.version=...").
var version = "dev"

const usage = `tether — Cursor remote tether

roles
  node                 device daemon (serves tailnet + local entry)
  daemon               watchdog that keeps node alive
  relay --config FILE  public relay (relay.toml; listens on loopback or a unix socket only)
  relay node-line      print this node's line for a relay's roster file
  mailbox serve|add|grant|watch|release|status|…
                       the mailbox for bots and agent seats (tether mailbox for details)
  hook <event>         entry called by host hooks; forwards stdin JSON to node
  hook install --print print the hooks.json entries to add yourself
  hook status [--file F]
                       read a hooks.json (default ~/.cursor/hooks.json) and say
                       whether it has every entry this build registers
  cursor verify|patch  Cursor adapter: verify / patch apply / patch revert; cursor hold|release for maintenance;
                       cursor subagents on|off|status: subagents may use every non-Max variant

setup
  setup [node] [--relay wss://HOST] [--relay-ssh USER@SERVER] [--yes] [--no-wait] [--no-pair]
                       set this computer up: identity and node.toml, the relay,
                       the startup service, Cursor's bridge patch, the Kiro and
                       DSH bridges when those apps are here, then pairing; asks
                       before each change to the system or an app
  setup relay [--host HOST] [--tunnel-token -|--no-tunnel] [--install-cloudflared] [--port 7430]
                       (Linux, root) a relay of your own: user, /etc/tether,
                       a hardened systemd service and a Cloudflare Tunnel
  setup check [--relay] [--config FILE] [--json]
                       read-only installation checks; --relay checks the server
  relay allow LINE     add a computer's roster line (tether relay node-line) to
                       the relay's roster; relay deny NODE-ID removes it

client verbs (talk to the local node; add --json for the raw answer)
  init                 create this device's identity and config skeleton
  pair [--no-wait]     issue a one-time pairing code (5 minutes, single use); with
                       [relay] in node.toml also a pairing link and its QR code,
                       then wait for a device to pair
  pair --node URL --code CODE [--name NAME]
                       pair this device with the node of another computer
  pair --link - [--name NAME]
                       pair this device with a node through its relay, with
                       the link read from stdin
  devices list         paired devices, their short numbers and their grants
  devices revoke ID    remove a device; ID is its id or its unique short number
  devices inherit ID   the device holds the account grants from now on; ID as for revoke
  devices grant|ungrant ID ACTION...
                       add or remove actions; ID is the device id or its unique short number
  grants [show|grant|ungrant ACTION...]
                       the account grants every inheriting device holds
                       (a newly paired device inherits; default every action
                       except those granted by name only: @by-name-only@)
  loads [--limit N]    how long the page's last opens took, as the devices
                       reported them (shell, first paint, online, list)
  confirm submit|get|withdraw|list|show|answer
                       confirmation requests a program on this computer asks
                       a device to answer (tether confirm for details)
  notify --source S --title T [--body B] [--ttl D]
                       a read-only notice for devices paired with this computer
                       (tether notify for details)
  approval status|on|off|list
                       whether sensitive changes wait for the owner's phone
                       (tether approval for details)
  push init            the key pair the node signs Web Push with
  mail key|seat|status|pause|resume|mcp
                       this computer's seats in the mailbox (tether mail for details)
  passkey list|add|revoke
                       passkeys that may approve new devices over the relay
  share create|list|revoke
                       one-conversation share links over the relay
                       (tether share for details)
  status               Cursor, bridge and the conversation in front
  list [--limit N] [--workspace DIR]
  new --prompt TEXT|- [--workspace DIR] [--model MODEL] [--effort LEVEL] [--from HOST:ID]
                       --from names the agent conversation asking for this one, as
                       codex|kiro|cursor|dsh|antigravity:ID (default: the one this shell runs in)
  open [DIR]           start Cursor if needed and open a new agent in DIR
                       (default: [workspace] default in the node's node.toml)
  send [--conversation ID] [--model MODEL] [--effort LEVEL] [--no-shortcode] TEXT...|-
                       a leading shortcode such as g47xhf selects that model and is left out of the text;
                       --no-shortcode sends the text as typed;
                       queued while the conversation is generating or asks a question;
                       a Cursor agent window takes it without coming to the front;
                       options go before the message (after a lone -- every word is text; - reads stdin)
  continue [--conversation ID] [--model MODEL] [--effort LEVEL]  Resume on an error card, else send 继续
  queue list|prioritize|move|cancel|edit --conversation ID [--item ID] [--position N] [TEXT|-]
                       options go before the message (after a lone -- every word is text; - reads stdin)
  read --conversation ID [--after ROWID] [--limit N]   messages, oldest first
  models [--conversation ID] [--set MODEL] [--effort LEVEL]  the models Cursor offers there, or pick one
  ask --conversation ID [--tool-call ID (--pick Q=OPT[,OPT]... --other Q=TEXT... | --skip) [--token T]]
                       the questions a Cursor agent waits on (Plan mode), or answer one
  answer --conversation ID --card ID --action approve|reject [--token T]
                       answer a card a Cursor conversation waits on, as read lists it;
                       --token is the card's token read printed when an agent answers for
                       a conversation it started (a card marked "only on the phone" is not)
  auto-resume on|off|status [--question-wait DUR]
                       this computer's 自动续跑: a Cursor conversation that stops is
                       resumed (Cursor's Resume, else 继续); an unanswered question
                       is skipped after DUR (default 0 never, else 1m–24h)
  execution status | HOST MODE [--confirm]  (local only)
                       show or set this computer's execution policy for one host
  usage [cursor|kiro|antigravity|codex|dsh] [--refresh]
                       how much of each host is left (numbers and a masked account)
  codex status|list|read|send|new|answer|stop|open|models
                       the Codex desktop app's conversations
                       (tether codex for details)
  kiro status|list|read|send|new|stop|answer|open|models
                       Kiro's agent (Agent Focus)
  kiro bridge install|uninstall|status        tether's bridge extension in Kiro
                       (tether kiro for details)
  dsh status|list|read|send|new|stop|answer|models
                       DSH sessions (DeepSeek Harness desktop shells)
  dsh bridge install|uninstall|status [--profile P]   tether's bridge in a DSH profile
                       (tether dsh for details; on this computer only)
  claude status|list|read|send|new|stop|answer|models
                       Claude Code CLI conversations (including Magpie)
  antigravity status|list|read|send|new|stop|answer|models
                       Antigravity conversations (the local language_server hub)

  account init|key|join|list|add|capture|switch|remove|check|sync|import
                       the Cursor and Kiro account pool the owner's computers
                       share through the mailbox (tether account for details)

  plugin list|status|install|remove|enable|disable|unit|run
                       installed plugins (tether plugin for details). list and
                       run can use --node / the relay; the other verbs cannot

  login status [--json] read local desktop and CLI login state
  login sync [--app cursor|kiro] [--dry-run] [--force] [--json]
                       sync enabled apps locally; no running node required

  release keygen --out FILE
                       write a new ed25519 release key (0600) and print its public key
  release sign --key FILE --version V --serial N --dir DIST
                       sign the tether binaries in DIST into manifest.json
  update [status|check|apply [--wait 30m]|auto on|off]
                       the node's own update: what it runs and what its release
                       source offers, ask now, install it, install by itself
  version [--json]     print version and protocol number; --json prints version and serial
  capabilities         list known actions and the default grant set

Every command accepts --config <node.toml>; $TETHER_CONFIG is the fallback.

status, list, new, open, send, continue, queue, read, models, ask, auto-resume, cursor subagents, usage, share, codex, kiro (but
kiro bridge), dsh (but dsh bridge), claude and antigravity also take --node URL
(https://host:port, or http://host:port to a tailnet address; $TETHER_NODE is
the fallback): they then run on the node of another computer through its
tailnet entry, signed with this device's identity. Set it up once: tether init
here, tether pair on the node's computer, then tether pair --node URL --code
CODE here.

Through a relay they take --node-id ID and/or --relay https://HOST instead
($TETHER_NODE_ID, $TETHER_RELAY): end to end with the node's key, recorded by
tether pair --link - here from the link tether pair shows on the node's
computer. pair, devices, grants, loads, login, push, passkey, release, confirm submit|get|withdraw and
plugin status|install|remove|enable|disable|unit run on this computer only; confirm
list|show|answer and plugin list|run take --node / the relay too.
`

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, withByName(usage))
		return 2
	}
	switch args[0] {
	case "version", "--version", "-v":
		for _, a := range args[1:] {
			if a == "--json" {
				_ = json.NewEncoder(stdout).Encode(struct {
					Version string `json:"version"`
					Serial  int64  `json:"serial"`
				}{version, update.CurrentSerial()})
				return 0
			}
		}
		fmt.Fprintf(stdout, "tether %s protocol v%d\n", version, protocol.Version)
		return 0
	case "help", "--help", "-h":
		fmt.Fprint(stdout, withByName(usage))
		return 0
	case "capabilities":
		cfg, _, _, err := loadConfig(configFlag(args[1:]))
		if err != nil {
			fmt.Fprintf(stderr, "tether capabilities: %v\n", err)
			return 1
		}
		if err := plugin.RegisterEnabled(cfg); err != nil {
			fmt.Fprintf(stderr, "tether capabilities: plugins: %v\n", err)
		}
		def := capability.DefaultSet()
		for _, a := range capability.All {
			mark := " "
			if def[a] {
				mark = "*"
			}
			fmt.Fprintf(stdout, "%s %s\n", mark, a)
		}
		for _, a := range capability.Dynamic() {
			fmt.Fprintf(stdout, "  %s\n", a)
		}
		fmt.Fprintln(stdout, "* = granted to a device paired with a passkey, which holds its own grants")
		fmt.Fprintln(stdout, "a device paired with the code or a link inherits the account grants instead: tether grants")
		fmt.Fprintf(stdout, "the grant %q stands for every action above and any added later, except those granted by name only: tether devices grant DEVICE-ID \"*\"\n", capability.Any)
		for _, a := range capability.DeviceOnly {
			fmt.Fprintf(stdout, "%s is granted per device only, never through the account grants\n", a)
		}
		for _, a := range capability.ByNameOnly {
			fmt.Fprintf(stdout, "%s is granted by name only (a device's or the account's), %q never covers it\n", a, capability.Any)
		}
		return 0
	case "init":
		return cmdInit(args[1:], stdout, stderr)
	case "setup":
		return cmdSetup(args[1:], stdin, stdout, stderr)
	case "hook":
		return cmdHook(args[1:], stdin, stdout, stderr)
	case "node":
		return cmdNode(args[1:], stderr)
	case "daemon":
		return cmdDaemon(args[1:], stdout, stderr)
	case "cursor":
		return cmdCursor(args[1:], stdout, stderr)
	case "status":
		return cmdStatus(args[1:], stdout, stderr)
	case "list":
		return cmdList(args[1:], stdout, stderr)
	case "new":
		return cmdNew(args[1:], stdin, stdout, stderr)
	case "open":
		return cmdOpen(args[1:], stdout, stderr)
	case "send":
		return cmdSend(args[1:], stdin, stdout, stderr)
	case "continue":
		return cmdContinue(args[1:], stdout, stderr)
	case "queue":
		return cmdQueue(args[1:], stdin, stdout, stderr)
	case "models":
		return cmdModels(args[1:], stdout, stderr)
	case "ask":
		return cmdAsk(args[1:], stdout, stderr)
	case "answer":
		return cmdAnswer(args[1:], stdout, stderr)
	case "auto-resume":
		return cmdAutoResume(args[1:], stdout, stderr)
	case "execution":
		return cmdExecution(args[1:], stdout, stderr)
	case "usage":
		return cmdUsage(args[1:], stdout, stderr)
	case "codex":
		return cmdCodex(args[1:], stdin, stdout, stderr)
	case "kiro":
		return cmdKiro(args[1:], stdin, stdout, stderr)
	case "dsh":
		return cmdDSH(args[1:], stdin, stdout, stderr)
	case "claude":
		return cmdClaude(args[1:], stdin, stdout, stderr)
	case "antigravity":
		return cmdAntigravity(args[1:], stdin, stdout, stderr)
	case "read":
		return cmdRead(args[1:], stdout, stderr)
	case "pair":
		return cmdPair(args[1:], stdin, stdout, stderr)
	case "devices":
		return cmdDevices(args[1:], stdout, stderr)
	case "grants":
		return cmdGrants(args[1:], stdout, stderr)
	case "login":
		return cmdLogin(args[1:], stdout, stderr)
	case "loads":
		return cmdLoads(args[1:], stdout, stderr)
	case "update":
		return cmdUpdate(args[1:], stdout, stderr)
	case "confirm":
		return cmdConfirm(args[1:], stdin, stdout, stderr)
	case "notify":
		return cmdNotify(args[1:], stdin, stdout, stderr)
	case "approval":
		return cmdApproval(args[1:], stdout, stderr)
	case "push":
		return cmdPush(args[1:], stdout, stderr)
	case "passkey":
		return cmdPasskey(args[1:], stdin, stdout, stderr)
	case "share":
		return cmdShare(args[1:], stdout, stderr)
	case "relay":
		return cmdRelay(args[1:], stdout, stderr)
	case "mailbox":
		return cmdMailbox(args[1:], stdout, stderr)
	case "mail":
		return cmdMail(args[1:], stdin, stdout, stderr)
	case "account":
		return cmdAccount(args[1:], stdin, stdout, stderr)
	case "plugin":
		return cmdPlugin(args[1:], stdin, stdout, stderr)
	case "release":
		return cmdRelease(args[1:], stdout, stderr)
	}
	fmt.Fprintf(stderr, "tether: unknown command %q\n\n%s", args[0], withByName(usage))
	return 2
}

// configFlag reads an optional --config value without treating the rest of
// the arguments as flags. capabilities uses it so a plugin index next to
// node.toml can add dynamic actions to the list.
func configFlag(args []string) string {
	for i, a := range args {
		if a == "--config" && i+1 < len(args) {
			return args[i+1]
		}
		if v, ok := strings.CutPrefix(a, "--config="); ok {
			return v
		}
	}
	return ""
}

// loadConfig resolves and reads node.toml. A missing file yields defaults and
// missing=true; any other problem is an error.
func loadConfig(flagValue string) (cfg config.Node, path string, missing bool, err error) {
	path = config.ResolvePath(flagValue)
	cfg, err = config.Load(path)
	if errors.Is(err, os.ErrNotExist) {
		return cfg, path, true, nil
	}
	return cfg, path, false, err
}

// cmdInit creates the device identity (0600) and, when absent, a commented
// node.toml next to it. It never overwrites an existing identity.
func cmdInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	cfgFlag := fs.String("config", "", "path of node.toml")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cfg, cfgPath, missing, err := loadConfig(*cfgFlag)
	if err != nil {
		fmt.Fprintf(stderr, "tether init: %v\n", err)
		return 1
	}
	if missing {
		if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
			fmt.Fprintf(stderr, "tether init: %v\n", err)
			return 1
		}
		if err := os.WriteFile(cfgPath, []byte(configSkeleton), 0o600); err != nil {
			fmt.Fprintf(stderr, "tether init: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "wrote config skeleton %s\n", cfgPath)
	}
	idPath := cfg.IdentityPath()
	id, created, err := identity.LoadOrGenerate(idPath)
	if err != nil {
		fmt.Fprintf(stderr, "tether init: identity: %v\n", err)
		return 1
	}
	if created {
		fmt.Fprintf(stdout, "created identity %s\n", idPath)
	} else {
		fmt.Fprintf(stdout, "identity already present %s\n", idPath)
	}
	fmt.Fprintf(stdout, "device id  %s\npublic key %s\n", id.ID(), identity.EncodePublic(id.Public()))
	return 0
}

const configSkeleton = `# tether node configuration. Paths may use ~ and $ENV.

[listen]
# Tailscale address of this device; leave empty until pairing is set up.
# tailnet = "100.64.0.9:7420"
# tls_cert = "~/.config/tether/tls/node.crt"   # from: tailscale cert <device>.<tailnet>.ts.net
# tls_key  = "~/.config/tether/tls/node.key"
local = "127.0.0.1:7421"

[cursor]
# executable = "~/AppData/Local/Programs/cursor/Cursor.exe"   # Windows
# executable = "/Applications/Cursor.app/Contents/MacOS/Cursor" # macOS (else Grok Build.app)
# workspaces = ["~/code/project"]
# Off by default: any local process can drive Cursor through its debug port.
# debug_port = 9333
# Relaunch Cursor whenever it is not running (off: tether starts it only
# when an action needs it).
# watch = true
# Empty: the adapter of the version the installed Cursor's product.json names.
# version = "3.32.24"

[workspace]
# Opened by cursor.open, codex.open and kiro.open (tether open, tether codex
# open, tether kiro open) when no folder is given.
# default = "~/code/project"

# [login_sync]
# interval = "60s" # minimum 10s
# [login_sync.cursor]
# enabled = false
# desktop_store = "" # empty = Cursor state database
# cli_store = "" # empty = platform credential store
# [dsh]
# disabled = false
# home = "~/.dsh"          # beta keeps its data in ~/.dsh-beta
# profile = "desktop"
# executable = ""          # empty = DSH NEXT on Windows, DSH Desktop.app on macOS

# [login_sync.kiro]
# enabled = false
# desktop_store = "" # empty = Kiro desktop token file
# cli_store = "" # empty = platform CLI database

[policy]
network_resume_limit = 3
auto_accept_model_terms = false
# Fallback only: allow another handler to accept first (0s to 1m).
model_terms_grace = "3s"
# With auto-resume on (tether auto-resume on, or the switch on the phone's 工具 page):
# attempts in a row per conversation, and automatic actions per hour on this computer.
# auto_resume_limit = 30
# auto_resume_hourly = 60

[fs_find]
# roots = ["~/code"]   # fs.find stays disabled until roots are listed and the device is granted

# Model-terms placeholder: validate against a real dialog sample before enabling.
# No built-in rule exists yet. Uncomment this block to classify matching cards.
# [[cursor.cards]]
# class = "model-terms"
# text = '(?i)(model|claude|fable).{0,200}(terms|agreement)|(terms|agreement).{0,200}(model|claude|fable)'
# buttons = ["Accept", "Agree", "I Agree", "Accept and Continue", "Continue", "Use This Model"]
# accept = ["Accept", "Agree", "I Agree", "Accept and Continue", "Continue", "Use This Model"]

# [[models]]
# name = "deepseek"
# base_url = "https://api.deepseek.com/v1"
# key_file = "~/.config/tether/keys/deepseek"   # 0600, key only, never in this file
# default = true
`
