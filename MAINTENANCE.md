# Dox 维护手册（Go + Wails）

Dox 当前只维护 Go + Wails v3 桌面端；旧的 Electron 源码、构建配置、NSIS 脚本和 Electron 验证脚本已移除。渲染层（`src/renderer`）与少量共享类型（`src/shared`）继续复用 Vue 3 实现。

## 1. 运行与构建

环境：Go 1.27.4、Node.js 24+、npm。Windows 桌面需要系统 WebView2 Runtime（Win10/11 通常已自带）。

```bash
npm install
node scripts/build-agent.mjs      # 构建 build/agent/dox-agent-linux-{amd64,arm64} 与 version.txt
npm run typecheck                 # vue-tsc
npm run build:wails:web           # 渲染层 → web/dist
npm run build:wails               # 当前平台桌面端（Windows → bin/dox.exe）
npm run build:wails:mac           # macOS arm64 交叉构建（purego）→ bin/dox.app
npm run build:wails:mac:intel     # macOS amd64 交叉构建（purego）→ bin/dox.app
npm run build:wails:mac:dmg       # macOS arm64 .app + DMG（purego，hdiutil 或纯 Go 后端）→ bin/dox.dmg
npm run build:wails:mac:intel:dmg # macOS amd64 DMG → bin/dox.dmg
npm run build:wails:release       # 生成 dist/ 发布资产（Windows）
```

说明：

- `build/agent/` 是 `go:embed` 的来源，运行 `go build` 前必须先执行 `node scripts/build-agent.mjs`（release/CI 已包含）。
- `scripts/build-wails.mjs` 会把额外参数透传给 `wails3 build`；macOS 构建使用 `-targets darwin/<arch> -tags purego`，不需要 Xcode（纯 Go 后端 `CGO_ENABLED=0`）。
- 发布资产：`dist/Dox-<version>-windows-amd64.exe`、`dist/latest.yml`、`dist/whatsnew.json`。版本号必须同时对齐 `package.json`、`wails.yaml`、`src/shared/whatsnew.json` 首条。
- 更新公告用 `node scripts/verify-release-version.mjs vX.Y.Z` 和 `node scripts/dump-whatsnew.mjs` 校验/导出。

## 2. 测试与验证

```bash
go build ./...
go vet ./...
go test ./...
go test -race ./internal/forward ./internal/agent ./internal/search ./internal/container ./internal/transfer ./internal/localfs ./internal/sshsvc ./internal/localpty
go test -race ./internal/desktop
```

- 远端 SSH 集成：设置 `DOX_TEST_HOST/DOX_TEST_USER/DOX_TEST_PASS` 后运行 `go test -run TestIntegrationSSH -v .`；容器集成同样需要测试主机与隔离容器（`TestIntegrationContainer` 会选一台运行中容器，谨慎在共享主机使用，优先写临时隔离测试）。
- 不要运行已删除的旧 `scripts/verify-*.mjs` Electron 验证脚本；保留的纯渲染层脚本 `verify-cwd-follow.mjs`、`verify-zmodem-prescan.mjs` 仅在需要时手动运行。
- 桌面 UI 验证可在 Windows 上通过 `DOX_USER_DATA_DIR=<临时目录> DOX_DEBUG_CDP_PORT=<端口> bin/dox.exe` 启动，用 Playwright `connectOverCDP` 驱动（项目已有依赖）。

## 3. 用户数据

`internal/store.UserDataDir()` 决定数据目录：

- Windows：`%APPDATA%\dox`
- macOS：`~/Library/Application Support/dox`
- Linux：`$XDG_CONFIG_HOME/dox` 或 `~/.config/dox`

`dox-config.json`、`dox-settings.json`、`dox-layout.json`、`dox-known-hosts.json`、`Local State`、`shell-integration/` 与 `updates/` 都在该目录；`DOX_USER_DATA_DIR` 可覆盖（测试/冒烟）。不要删除或清空用户数据目录。

## 4. 代码地图

- `main.go`：Wails 应用启动、窗口（Windows/Linux 无边框；macOS 保留原生 `hiddenInset` 红绿灯标题栏）、WebView 用户数据、嵌入渲染层/`build/icon.png`/dox-agent 二进制与 shell integration 脚本。
- `internal/desktop/`：桌面应用层，渲染层通过唯一绑定方法 `main.DoxBridge.Call(method,argsJSON)` 调用（包 main 的薄适配器）；事件通过 `dox:event` 发回。
  - `bridge.go`：方法分发、设置、生命周期钩子。
  - `bridge_ssh.go`、`bridge_files_remote.go`、`bridge_files.go`：SSH/SFTP/本地文件。
  - `bridge_container.go`、`bridge_container_archive.go`：容器列表/shell/文件、agent 分块直传、归档流、raw-tar 下载。
  - `bridge_transfer.go` + `internal/transfer`：传输队列（SFTP、tar 整流、容器）。
  - `bridge_compose.go`、`bridge_forward.go`、`bridge_search.go`、`bridge_ai.go`、`bridge_updater.go`、`bridge_cli.go`。
  - `window.go`、`platform*.go`、`updater_wait*.go`：窗口选项与平台适配。
- `internal/agent`：dox-agent 管理器；单飞建立 serve 通道、幂等 watch、SSH 生命周期 `Invalidate/Rebuild`、可靠卸载、archive/tunnel 事件分发。
- `internal/sshsvc`：SSH 会话、跳板、60s 握手超时、per-generation keepalive、宿主断开后容器 exec 通道孤儿保活。
- `internal/container`：嵌套容器链、legacy 格式降级、shell 探测分类、镜像操作。
- `internal/forward`：本地/远程转发、容器 tunnel 后端。
- `internal/search`：SSH/容器/本地搜索（agent ≥0.7.0，本机 node 兜底）。
- `internal/secrets`：Windows DPAPI/OSCrypt（`Local State`）；macOS 系统钥匙串（`/usr/bin/security`，默认 service `com.dox.terminal` / account `os-crypt-key`）；Linux 返回未实现错误，禁止回退明文。`DOX_KEYCHAIN_SERVICE` 仅供测试隔离使用。
- `internal/localpty`：本地 shell 检测、PTY 会话、chunk 批处理；Unix 启动终端前合并一次 login+interactive shell 环境（恢复 Homebrew/pyenv 的 PATH 等，10s 缓存与失败熔断）；`internal/localpty/scripts` 为 shell integration 脚本。
- `agent/`：独立 Go module，编译成静态二进制嵌入桌面端。
- `src/renderer`、`src/shared`：Vue 界面与类型；渲染层只通过 `window.api` 访问能力（桥接在 `src/renderer/src/wails-api-bridge.ts`）。

## 5. 关键约束

1. **远端助手 opt-in**：不静默安装；卸载必须校验 receipt；安装校验平台/架构。
2. **会话 id 路由**：`local-*` 本地、`container-*` 容器标签、其余 SSH 会话；容器标签挂在父会话 transport 上，宿主标签关闭时保活到最后一个容器关闭。
3. **容器传输优先级**：目录下载 raw-tar（容器有 sh+tar）→ agent 归档流（≥0.9.0）→ 逐文件回退；目录上传 agent 归档流（≥0.9.0）→ 逐文件；单文件 agent 分块流（≥0.9.6）→ docker cp 接力。
4. **归档安全**：解压拒绝 `..`、绝对路径、符号链接父级与链接目标；下载先写 `.dox-part` 再原子改名；取消清理临时文件。
5. **传输队列**：并发 8、可取消、会话/SSH 世代失效检查；失败保留可续传部分，取消清理。
6. **调度与并发**：共享清单/锁文件串行修改；不自动 commit/push/发布/部署；保留用户数据。
7. **macOS 限制**：应用内更新仅 Windows；`.app`/`.dmg` 未签名、未公证；Linux 凭据加密未实现。

## 6. 发布流程（Windows）

1. 更新版本号：`package.json`、`wails.yaml`、`src/shared/whatsnew.json` 顶部公告。
2. 本地验证：`go test ./...`、`npm run typecheck`、`node scripts/build-agent.mjs`、`npm run build:wails`、`npm run build:wails:release`。
3. 打 tag `vX.Y.Z` 并推送，CI 校验版本、构建资产并上传 Release（`latest.yml` 指向 `Dox-<version>-windows-amd64.exe`，`gh-proxy.org` 镜像优先）。
4. 更新器状态与镜像策略在 `bridge_updater.go`；`sha512`/size 来自 `latest.yml`。

## 7. macOS 构建与验证

- 应用图标统一由 `wails.yaml` 的 `project.icon: build/icon.png` 生成（`.icns`/`.ico` 与 `.app/Contents/Resources/icons.icns`），不要改回 Wails 默认图标。`scripts/build-wails.mjs` 会在 macOS 构建后移除 Wails v3.1.0 自带的 `Assets.car`（Wails 默认 W 图标）和 `Info.plist` 中的 `CFBundleIconName`，确保 Finder/Dock 使用 Dox 的 `icons.icns`；生成 DMG 时基于修正后的 `.app` 重新打包。
- 交叉编译：`npm run build:wails:mac`（`-targets darwin/arm64 -tags purego`）在 Windows/Linux 主机即可产出 `bin/dox.app`；`npm run build:wails:mac:dmg` 可在任意平台用 Wails 纯 Go DMG 后端产出 `bin/dox.dmg`（包含 `dox.app` 与 `Applications` 链接）。
- CI `macos` job 在 `macos-latest` 上运行 `CGO_ENABLED=0 go test -tags purego ./...`（包含真实 macOS 钥匙串凭据测试），仅构建 arm64 DMG，使用 `hdiutil verify`/挂载/`lipo -archs` 校验（同时确认只有 `icons.icns`、无 `Assets.car`/`CFBundleIconName`）；tag 推送时自动上传 `Dox-<version>-macos-arm64.dmg` 到对应 Release，`workflow_dispatch` 可填写 `release_tag` 给已有 Release 补传，同时上传 `dox-macos` artifact。
- 尚未完成：真机 GUI 验收（窗口、WebKit、本地 shell）、Developer ID 签名与公证；自动更新为 Windows 专用。