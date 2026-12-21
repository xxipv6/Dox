# Dox

Dox 是一个面向远程开发的桌面工作区：把 SSH 终端、SFTP 文件管理、容器、端口转发和主机监控放在同一个窗口里。当前版本基于 **Go + Wails v3**，渲染层使用 Vue 3；旧 Electron 实现已移除。

[下载最新版本](https://github.com/xxipv6/Dox/releases/latest)

## 为什么用 Dox

- **一个远程工作区**：终端、目录、容器和转发绑定到同一台设备，切换标签即可继续工作。
- **远端操作少绕路**：文件夹传输使用 tar 整流，远端删除和复制优先使用服务器本地命令，减少高延迟链路上的往返。
- **本地与远端一致**：本地 shell 也有终端、文件面板、编辑器和传输队列。
- **助手按需安装**：`dox-agent` 只有在用户明确点击安装时才推送到主机或容器，不静默改动远端环境。

## 核心功能

### 终端与工作区

- SSH 密码 / 私钥登录，多标签和分屏；支持 ProxyJump（最多三层）与 known_hosts 指纹确认。
- 平铺：一键把所有标签铺成一屏网格（看日志、改配置、盯进程同屏）；配合广播下发可一次输入同时打进多个会话。
- 断线重连、状态提示、终端搜索、选中复制，以及 Ctrl/Cmd 点击绝对路径直达文件面板或编辑器。
- Cmd/Ctrl + 滚轮调节终端字号（触控板捏合同效），实时生效并记住。
- 本地 shell：Windows 的 cmd、PowerShell、pwsh、Git Bash、WSL；macOS/Linux 的 bash、zsh、fish。
- 跟踪当前目录，恢复标签布局；拖入文件可上传到远端当前目录，或在本地终端粘贴已转义的路径。
- rz/sz（ZMODEM）文件传输。

### SFTP 与文件面板

- 浏览、新建、重命名、递归删除、排序、面包屑和目录历史。
- 内置查看 / 编辑器，保存时检查远端 mtime，避免覆盖他人修改。
- Ctrl/Cmd+A 全选、C/V 复制粘贴、F 按名过滤；远端同会话复制走 `cp -a`，不经本机中转。
- 传输队列支持并发 8、进度、取消、断点续传和拖拽上传；文件夹优先走 tar 整流，目标不支持 tar 时自动回退逐文件传输。
- 远端就地打包 tar.gz、目录磁盘用量和 du 分解；右键可在终端打开当前目录。

### Docker / Podman

- 查看本机或 SSH 远端容器，进入 shell、查看日志、启动、停止和删除。
- 容器标签独立于宿主机连接；支持嵌套 `docker exec`，也能进入 distroless 容器。
- 容器文件浏览、编辑、上传、下载和打包；agent 0.9+ 的目录上传/下载使用 Go tar 归档流，整个文件夹一条任务，旧 agent 保留逐文件回退；不在容器留下临时归档。

### 远程助手与网络

- `dox-agent` 提供 CPU / 内存、网络连接、进程、监听端口和静默命令执行。
- 发现新监听端口时提醒，并可一键创建转发。
- 端口转发支持本地 `-L`、远程 `-R`，以及 SOCKS5（等效 `ssh -D`）。

### 效率与界面

- 快捷命令片段：注入终端、仅粘贴，或通过 agent 静默执行。
- 应用内自动更新（Windows）：镜像源优先、GitHub 兜底，检测到新版本后台下载，重启即装；发现新版即可查看更新内容，看完再决定装不装。
- CLI 伴侣：`dox .` 打开当前目录，`dox user@host` 直接连接设备；单实例转发避免重复启动。
- 晴空 / 冷夜 / 跟随系统三种主题，标题栏和终端主题同步切换。
- 标题栏常驻显示每个 AI 账号的 5 小时和 7 天额度；Key 使用系统凭据保护（Windows DPAPI / macOS 钥匙串）。

## 下载与安装

GitHub Releases 目前发布 Windows 安装包；CI 同时构建未签名 macOS DMG（Actions 产物）：

| 平台 | 产物 | 状态 |
| --- | --- | --- |
| Windows | `Dox-<version>-windows-amd64.exe` | 构建与自动更新可用 |
| macOS（Apple Silicon） | `Dox-<version>-macos-arm64.dmg` | CI 构建、挂载与架构校验通过；未签名，需在 macOS 实机完成 GUI 验收 |
| macOS（Intel） | `Dox-<version>-macos-amd64.dmg` | CI 构建、挂载与架构校验通过；未签名 |

Windows 未签名安装包可能触发 SmartScreen，选择“仍要运行”。macOS 未签名应用首次打开需在“系统设置 → 隐私与安全性”中允许。

## 开发

环境：Go 1.27.4、Node.js 24+、npm。

```bash
npm install
node scripts/build-agent.mjs      # 交叉编译 dox-agent（linux/amd64 + arm64）→ build/agent/
npm run typecheck                # 渲染层类型检查（vue-tsc）
npm run build:wails:web          # 只构建渲染层 → web/dist/
npm run build:wails              # 渲染层 + Wails 构建当前平台 → bin/dox.exe
npm run build:wails:mac          # 交叉构建 macOS arm64 .app → bin/dox.app
npm run build:wails:mac:intel    # 交叉构建 macOS amd64 .app → bin/dox.app
npm run build:wails:mac:dmg      # 构建 macOS arm64 .app + .dmg → bin/dox.dmg（纯 Go 也可在 Windows/Linux 上打包）
npm run build:wails:mac:intel:dmg  # 构建 macOS amd64 DMG → bin/dox.dmg
npm run build:wails:release      # 生成 dist/Dox-<version>-windows-amd64.exe + latest.yml + whatsnew.json
```

测试：

```bash
go vet ./...
go test ./...
go test -race ./internal/forward ./internal/agent ./internal/search ./internal/container ./internal/transfer ./internal/localfs ./internal/sshsvc ./internal/localpty
go test -race .
```

远程实机测试（可选）：设置 `DOX_TEST_HOST` / `DOX_TEST_USER` / `DOX_TEST_PASS` 后运行 `go test -run TestIntegrationSSH .` 和 `go test -run TestIntegrationContainer .`（后者需要在测试机上有可写的隔离测试容器）。

维护约束、代码地图和发布流程见 [MAINTENANCE.md](MAINTENANCE.md)。

## 技术栈

| 层 | 选型 |
| --- | --- |
| 桌面框架 | Go 1.27.4、Wails v3.1.0（Windows WebView2；macOS purego 交叉构建） |
| UI | Vue 3.5、Pinia 4、Vite 8、TypeScript 5.9 |
| 终端 | xterm 6（fit、search、web-links、webgl）、go-pty |
| SSH / SFTP | Go `golang.org/x/crypto/ssh`、`github.com/pkg/sftp` |
| 远程助手 | Go 静态二进制，NDJSON over SSH exec |
| 配置与凭证 | 用户数据目录 JSON；Windows DPAPI/OSCrypt、macOS 钥匙串 |
| 语言 | Go 1.27、TypeScript 5.9 |

## 项目结构

```text
main.go                  Wails 启动入口、窗口、嵌入渲染层与 shell integration 脚本
bridge*.go               DoxBridge：对外 Call 方法（会话、SFTP、容器、转发、搜索、传输、更新等）
internal/
  agent/                 dox-agent 管理器（SSH/容器 serve 通道）
  container/             容器列表、shell、镜像与嵌套 runtime
  forward/               端口转发与容器 tunnel（-L/-R/SOCKS5）
  localenv/              登录 shell PATH 解析
  localfs/               本地文件系统与目录监听
  localpty/              本地 PTY 与会话管理；scripts/ 为 shell integration 脚本
  search/                本机/远端文件搜索
  secrets/               系统凭据加密
  store/                 用户配置、布局、会话与凭据持久化
  transfer/              SFTP/tar/容器传输队列
  localpty/scripts/      shell integration 脚本（bash/zsh/fish/pwsh）
agent/                   dox-agent Go 源码（独立 module）
build/agent/             scripts/build-agent.mjs 交叉编译产物（gitignore）
src/renderer/            Vue 界面、标签栏、终端、文件面板和设置
src/shared/             渲染层与桥接层共用类型、常量、更新公告
scripts/                 agent/Wails 构建、release 与少量渲染层校验脚本
```

## 已知限制

- macOS 已实现系统钥匙串凭证加密（SSH 密码 / 私钥口令 / AI Key），CI 在真实 macOS runner 上运行凭据测试并校验 DMG；尚未在真机上完成窗口、WebKit 与本地 shell 的 GUI 验收；应用内更新仅支持 Windows；`.app`/`.dmg` 未签名、未公证，首次打开需要允许未知开发者。
- Linux 暂无发布构建流程；Linux 凭据加密尚未实现（保存密码/AI Key 会返回明确错误，不会明文落盘）。
- 远端没有 OSC 7 时，脚本内部 `cd` 可能无法被面板准确跟踪，可手动刷新目录。
- 符号链接在递归传输和删除时按链接本身处理，不跟随进入目标目录。

## License

MIT