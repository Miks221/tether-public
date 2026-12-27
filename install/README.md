# Tether 安装与部署

Tether 使用同一个程序，按角色启动：

| 安装位置 | 角色 | 做什么 |
| --- | --- | --- |
| 运行 AI 应用的 Mac / Linux / Windows 电脑 | node | 读取和操作这台电脑上的应用，保存本机身份 |
| 自己的 Linux 服务器 | relay | 提供 HTTPS 网页和加密转发，不登录 AI 账号 |
| 手机或其他电脑的浏览器 | client | 打开网页，配对后使用；不需要安装命令行程序 |

## 最短路径

已经有自己的中继：直接安装电脑端。没有中继：先部署服务器，再安装电脑端。

### 1. 服务器：一条命令部署

准备一台使用 systemd 的 Linux 服务器、一个自己的域名，以及这个域名对应的 Cloudflare 账号。自动隧道模式需要域名托管在 Cloudflare；首次授权需要你在浏览器确认。

```sh
curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- relay --host relay.example.com
```

把 `relay.example.com` 换成自己的域名。安装器会请求 sudo，安装 Tether、独立服务用户和 systemd 服务；缺少 cloudflared 时，从 Cloudflare 官方 GitHub 发布下载，核对发布记录中的大小和 SHA-256 后安装。已有 cloudflared 会继续使用。

跟随输出完成 Cloudflare 登录授权；程序创建专用隧道、配置域名，并检查 HTTPS 入口。账号登录、域名所有权和授权必须由服务器所有者完成，程序不代替这些步骤。网络或 DNS 未就绪会返回失败，修复后重新运行同一命令即可继续。

已有 HTTPS 反向代理，可只安装中继：

```sh
curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- relay --host relay.example.com --no-tunnel
```

反代指向 `127.0.0.1:7430`，支持 WebSocket，并用可信的客户端地址覆盖 `CF-Connecting-IP`。不要直接透传客户端自行提供的同名请求头。管理端口 `7431` 仅供服务器本机使用，不能公开。`--no-tunnel` 只完成本地中继部署，公网 HTTPS 由你的反代提供。

已有 Cloudflare Tunnel Token 时，先将安装脚本下载到文件，再执行：

```sh
curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh -o install.sh
sh install.sh relay --host relay.example.com --tunnel-token -
```

按提示在终端输入 Token，不要把 Token 写在命令参数里。Token 模式的公网域名路由需在 Cloudflare 中指向 `http://127.0.0.1:7430`。

### 2. 电脑：安装并接入自己的中继

以使用 AI 应用的普通用户运行，**不要 sudo 安装电脑端**：

```sh
curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- node --relay https://relay.example.com
```

安装器识别 macOS / Linux、Apple Silicon / ARM64 / AMD64；创建独立本机身份和配置，安装常驻服务，检查已安装的应用，再引导配对。每项系统或应用修改会先询问；`--yes` 表示确认这些步骤，包括支持的宿主补丁，因此应先确认将修改哪些应用。

- macOS：使用当前用户的 LaunchAgent，登录后自动启动。
- Linux：使用当前用户的 systemd user 服务，不把 AI 应用改成 root 运行。若需要退出 SSH / 注销后继续运行，由管理员执行一次 `sudo loginctl enable-linger 用户名`。
- Windows：使用当前用户的后台任务；安装完成后新开终端使用 `tether`。
- 没有图形登录会话的 Mac、没有 systemd 用户会话的 Linux，需要先准备可用的用户会话；安装器会报告原因，不把没启动的服务算作就绪。

Windows 64 位用户下载 `tether-windows.zip`、解压后在普通用户 PowerShell 中执行：

```powershell
powershell -NoProfile -ExecutionPolicy Bypass -File .\install.ps1 node --relay https://relay.example.com
```

`Bypass` 只作用于这一进程，不修改全局执行策略。Windows 包没有 Authenticode 签名；如果设备组织策略禁止运行，请由管理员审核，不关闭系统整体安全策略。ARM Windows 需要 x64 模拟。在线安装也可从同一 Release 下载 `install.ps1` 后执行，它只从该公开仓的 Release 下载程序。

第一次接入需在服务器登记这台电脑。电脑端会输出一条 `sudo tether relay allow '…'`，将整条命令放到自己的中继服务器执行即可。它只包含设备标识和公钥，不包含私钥。

如果已有服务器的 SSH 登录、可信主机记录和免交互 sudo 权限，可以省去复制登记步骤：

```sh
curl -fsSL https://github.com/Miks221/tether-public/releases/latest/download/install.sh | sh -s -- node \
  --relay https://relay.example.com --relay-ssh operator@your-server
```

这个选项仅在你确认后，把本机公钥加入指定服务器的名单；不生成 SSH 密钥、不关闭主机校验、不修改服务器 sudo 策略。SSH 不可用时会保留手动登记命令。

### 3. 手机：打开配对链接

电脑安装最后会输出一次性配对链接 / 二维码。在手机打开并确认；需要 PWA 时，在浏览器菜单选择添加到主屏幕。配对链接过期后，在电脑运行：

```sh
~/.local/bin/tether pair
```

仅打开网址或拿到安装包，不会自动获得任何电脑的访问权限。每次全新安装生成自己的身份，软件包不含节点名单、账号、登录态、配对链接或预先授权。下载域名只是公共软件分发地址，不是默认接入网络。

## 离线安装包

解压 `tether-macos.zip`、`tether-linux.tar.gz` 或 `tether-windows.zip`。macOS 可双击 `install.command`，也可以在终端执行；Linux 使用终端：

```sh
sh install.command node --relay https://relay.example.com
```

macOS 包保留发布方代码签名，但当前未经过 Apple 公证。首次打开若被系统拦截，确认来自可信下载入口后，在「系统设置 → 隐私与安全性」允许这一次打开；不要关闭系统整体安全检查。终端运行安装入口时，先切换到解压后的文件夹。

Linux 包也可以部署服务器：

```sh
sh install.command relay --host relay.example.com
```

macOS / Linux 包内含本系统两种架构，Windows 包内含 AMD64 程序；都有原始发布清单、签名和安装器。Tether 程序从本地安装，不再下载；中继连接、Cloudflare 授权及缺失的 cloudflared 仍需要网络。首次复制会核对清单中的文件大小和 SHA-256；清单签名随包保留，后续内置更新独立验证发布签名。不要把“本地文件校验”理解为对任意来源整包的独立真实性证明，应从可信分发入口取得安装包。

下载后可对照同一 Release 的 `SHA256SUMS`：macOS 使用 `shasum -a 256 文件名`、Linux 使用 `sha256sum 文件名`、Windows 使用 `Get-FileHash -Algorithm SHA256 文件名`。摘要确认文件一致性，不能为来自未知渠道的文件与摘要同时背书。

## 安装检查与常用操作

若 `tether` 不在 PATH 中，电脑端把下面的 `tether` 替换为 `~/.local/bin/tether`；服务器端为 `/usr/local/bin/tether`。

| 操作 | 命令 |
| --- | --- |
| 检查电脑安装 | `tether setup check` |
| 检查服务器 | `sudo tether setup check --relay` |
| 输出结构化检查结果 | `tether setup check --json` |
| 继续未完成的电脑配置 | `tether setup` |
| 再次配对 | `tether pair` |
| 检查更新 | `tether update check` |
| 安装已发现的节点更新 | `tether update apply` |
| 开启节点自动更新 | `tether update auto on` |
| 查看 Linux 节点服务 | `systemctl --user status tether-daemon` |
| 查看 Linux 节点启动日志 | `journalctl --user -u tether-daemon` |
| 查看中继服务 | `sudo systemctl status tether-relay` |
| 查看中继日志 | `sudo journalctl -u tether-relay` |

检查命令不修改配置、身份、授权或服务。退出码 `0` 表示检查通过，`1` 表示尚有项目待处理，`2` 表示命令参数错误。公网检查确认 HTTPS 页面可达，不代替最终的设备连接和配对验证。

节点自动更新默认关闭；手动更新保留签名校验和空闲等待。中继服务器升级重新执行服务器安装命令即可。升级前先备份服务器配置和节点名单；备份中含敏感内容，应留在自己的安全存储，不放进分发包。

## Codex 双端使用

Tether 发送后立即显示用户气泡，下方进度条表示正在等待发送回执。回执不明时保留「待确认」，不要再次发送同一条。真正入队的消息显示在排队区；「在 Codex 排队」只表示原生队列已接收，不表示已经开始。原生队列回执尚不支持回读桌面端的删除操作。

生成中发送默认用 Codex 的 `turn/steer` 追加到当前轮次。重复选择当前模型和推理强度也可插话；切换模型、强度、执行权限或等待审批时，消息按顺序排队。桌面独占对话、无法插话时，网页保留草稿，点「改为排队」才按排队方式发送。

点 Tether 队列里的正文或铅笔可原地编辑，点对勾保存，点叉或按 Esc 取消。桌面端按 Enter 保存、Shift+Enter 换行，手机键盘回车换行。编辑不改变队列顺序或下方草稿。

要让桌面和 Tether 不争夺对话写权限，两端必须连接**同一个本机 app-server daemon**。仅给独立进程增加沙箱权限不能解决写者冲突。

- 已验证 Codex CLI `0.179.0-alpha.5.1` 的 Unix 共享连接；不同桌面版本须核对其是否支持本机 daemon。
- 先正常结束工作并退出桌面应用，再用与桌面相同版本的内置 `codex`、相同的 `CODEX_HOME` 执行 `codex app-server daemon start`。不要在有活跃工作时 restart daemon。
- 支持此能力的 macOS 桌面，在下次启动前执行 `launchctl setenv CODEX_APP_SERVER_USE_LOCAL_DAEMON 1`；不能同时启用 `CODEX_APP_SERVER_FORCE_CLI=1` 或自定义 CLI override。这个环境设置属于当前登录会话，注销后需重新设置。撤回使用 `launchctl unsetenv CODEX_APP_SERVER_USE_LOCAL_DAEMON`，下次正常启动恢复原模式。
- Tether 自动连接受保护、同用户的 control socket，不打开 TCP 监听，不修改账号、项目或沙箱设置。没有共享服务时保留独立进程与队列路径；Windows 当前仍使用原有路径。
- Tether 更新不会替你重启 Codex，也不会自动切换正在运行的桌面。因此，未完成上述运行方式切换时，桌面独占的轮次仍只能排队。

## 重跑、重装与清理

- 相同版本重复安装会复用程序并继续 setup；已有配置、身份和配对不会重新生成。
- 发现电脑端已有不同版本，安装器停止覆盖并提示使用内置更新。确实要重装程序时，可使用 `TETHER_REPLACE=1 sh install.command …`；这只替换可执行文件，不清除数据。
- 只复制程序、暂不配置：`TETHER_NO_SETUP=1 sh install.command`。
- 指定另一个安装目录：`TETHER_BIN_DIR=/绝对路径 sh install.command …`。最终程序位置是符号链接时拒绝覆盖。
- 停用 Linux 节点：`systemctl --user disable --now tether-daemon`。停用中继：`sudo systemctl disable --now tether-relay tether-cloudflared`。保留配置便于恢复，不自动删除身份或账号数据。

## 制作分发包

发布方用已签名、完整的发布目录制作，不读取运行中电脑的配置：

```sh
sh install/bundle.sh /path/to/signed-release /path/to/output
```

仅打包对应平台程序、公开清单与签名、安装脚本和本手册。输出目录中已有同名包会拒绝覆盖。Windows 离线安装器自动识别旁边的 `releases` 文件夹；也可设置 `TETHER_BUNDLE_DIR` 指向解压目录。Windows 的重装、仅安装程序和自选目录使用同名环境变量，例如 `$env:TETHER_NO_SETUP='1'`。
