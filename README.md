# Tether

从手机、浏览器或另一台电脑查看和操作自己的 AI 开发会话。支持的宿主包括 Cursor、Codex、Kiro、DSH、Antigravity 和 Claude Code；各宿主、版本和平台的能力以运行状态页为准。

## 下载与安装

- [正式发布与安装包](https://github.com/Miks221/tether-public/releases/latest)
- [安装、部署与更新手册](install/README.md)
- [从源码构建及发布](文档/操作手册/发布维护.md)
- [界面组件规范](文档/参考资料/界面组件规范.md)
- [已知问题与测试例外](文档/参考资料/已知问题.md)

| 平台 | 安装包 | 包含架构 |
| --- | --- | --- |
| macOS | `tether-macos.zip` | Apple Silicon ARM64、Intel AMD64 |
| Linux | `tether-linux.tar.gz` | ARM64、AMD64 |
| Windows | `tether-windows.zip` | AMD64；ARM 系统依赖 x64 模拟 |
| 手机 / 浏览器 | 打开自己中继的 HTTPS 网页 | PWA，无需命令行安装 |

这是命令行程序、后台服务与 Web/PWA 的发行包；`console/` 和 `ios/` 为附带源码，不提供签名桌面 GUI 或 iOS 安装包。

Tether 使用同一个程序运行电脑节点或 Linux 中继。需要自己的中继、域名及设备配对；下载软件不会自动加入维护者或其他用户的网络。安装包不携带账号、设备身份或登录态。

macOS 包未经过 Apple 公证，Windows 程序没有 Authenticode 签名。发布清单有独立的更新签名；它不等于操作系统认证。安装前请阅读手册中的校验和首次运行说明。

## 源码与审计

插件开发：[Codex 失败续跑插件接口](文档/参考资料/Codex失败续跑插件接口.md)。安装包提供宿主接口，续跑策略由本机单独安装的服务插件提供。

本仓每个正式版本对应一个脱敏快照提交与版本标签。源码、测试、安装脚本及更新协议可供查看和核对；开发过程历史不在本仓。正式安装包从对应公开提交构建，Release 附带构建元数据、文件校验和与签名清单。

```sh
go test ./...
go build -trimpath -o tether ./cmd/tether
```

直接源码构建不含发布公钥，默认不会自动更新为官方发布。不要把个人配置、账号数据或真实会话加入构建目录。

## 许可与依赖

目前未为项目自有代码授予额外开源许可证；公开可见不等于 MIT、Apache 等许可。第三方依赖和字体保留各自许可证，见 [第三方说明](THIRD_PARTY_NOTICES.md)。
