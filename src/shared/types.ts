/** 认证方式：密码 或 私钥 */
export type SshAuth =
  | { type: 'password'; password: string }
  | { type: 'key'; privateKeyPath: string; passphrase?: string }

/**
 * safeStorage 解密失败的错误标记（嵌在 Error.message 里跨 IPC 传递）。
 *
 * 密文与系统钥匙串绑定：换机 / 重装 / 钥匙串重置 / dev 与打包版身份不同，
 * 老密文就永久解不开 —— 唯一出路是用户重新输入。渲染层靠这个标记识别出
 * 「该弹编辑框让人重输密码了」，而不是把它当普通连接错误。
 */
export const AUTH_DECRYPT_FAILED = '[AUTH_DECRYPT_FAILED]'

/** 系统文件拖入事件（Wails 原生文件拖放；路径由宿主进程从 WebView2 File 对象解析） */
export interface NativeFileDrop {
  files: string[]
  target?: {
    x: number
    y: number
    id?: string
    classList?: string[]
    attributes?: Record<string, string>
  }
}

/** 完整连接配置：仅用于用户主动提交的临时连接；已保存凭证不得由主进程回传渲染层 */
export interface SshSessionConfig {
  host: string
  port: number
  username: string
  auth: SshAuth
  /** 跳板机：指向另一条已保存会话的 id，支持多级嵌套（主进程限 3 层） */
  jumpHostId?: string
}

export type SessionStatus = 'connecting' | 'connected' | 'reconnecting' | 'closed' | 'error'

/** 渲染进程可见的会话状态（不含任何敏感信息） */
export interface SessionStatusEvent {
  id: string
  status: SessionStatus
  error?: string
  /** status = reconnecting 时的第几次尝试（从 1 开始） */
  attempt?: number
  /** 本次退避时长，用于界面提示「N 秒后重试」 */
  delayMs?: number
  /** status = connected 且是重连成功后发出（不是首次连接） */
  reconnected?: boolean
}

/** dox-agent watch_stats 推送的单卡状态（nvidia-smi 存在才有这项） */
export interface AgentGpuStat {
  name: string
  util_percent: number
  mem_used_mb: number
  mem_total_mb: number
}

/** dox-agent watch_stats 推送帧（CPU 为两次采样差分百分比） */
export interface AgentStatsPayload {
  cpu_percent: number
  mem_total_mb: number
  mem_used_mb: number
  gpus?: AgentGpuStat[]
  /** 帧间 CPU 差分 top3（0.5.0 起；老 agent 没有这帧字段） */
  top_procs?: { pid: number; command: string; cpu_percent: number; mem_percent: number }[]
  /** 每核使用率（0.6.0 起；性能监控的格子图，老 agent 没有则只显示总 CPU） */
  cpus?: number[]
}

// ---- 性能监控：连接表（agent 0.6.0 net_conns）----

export interface NetConn {
  proto: string
  local_addr: string
  local_port: number
  remote_addr: string
  remote_port: number
  state: string
  pid?: number
  process?: string
}

export interface NetConnsResult {
  conns: NetConn[]
  truncated: boolean
}

/** 可返回渲染层的设备摘要；密文与解密认证都只保留在主进程存储层 */
export interface SavedSession {
  id: string
  name: string
  host: string
  port: number
  username: string
  authType: 'password' | 'key'
  privateKeyPath?: string
  group?: string
  /** 跳板机：另一条已保存会话的 id */
  jumpHostId?: string
}

/** 保存会话时渲染进程提交的表单（明文密码仅在此次 IPC 调用中存在） */
export interface SaveSessionInput {
  id?: string
  name: string
  host: string
  port: number
  username: string
  authType: 'password' | 'key'
  password?: string
  privateKeyPath?: string
  passphrase?: string
  group?: string
  jumpHostId?: string
}

/** 终端初始尺寸（shell 建立后由 xterm 的 resize 事件持续修正） */
export interface TermSize {
  cols: number
  rows: number
}

/** SFTP 目录条目（path 为远端 posix 绝对路径） */
export interface FileEntry {
  name: string
  path: string
  isDir: boolean
  isSymlink: boolean
  size: number
  /** 秒级时间戳 */
  mtime: number
}

/** 界面主题。'system' 跟随操作系统的深浅色设置 */
export type UiTheme = 'light' | 'dark' | 'system'

/**
 * 应用设置（界面主题/终端配色/字体/本地 shell）。
 *
 * 与布局一样存在主进程，不放渲染进程的 localStorage —— 打包后渲染进程从
 * file:// 加载，往那个源写 localStorage 不会落盘，用户改完设置重启就丢。
 */
export interface AppSettings {
  /**
   * 终端配色预设 id。
   *
   * `'auto'` 是**哨兵值不是预设**：表示「跟随界面主题」，由渲染层按当前
   * 界面深浅解析成具体的亮/暗终端预设。老配置里存的是具体预设 id，
   * 那种情况就按手动覆盖处理，不去动用户的选择。
   */
  themeId: string
  /** 界面主题：亮色 / 深色 / 跟随系统 */
  uiTheme: UiTheme
  fontSize: number
  fontId: string
  /** 连字需要 DOM 渲染器（WebGL 逐字形绘制，无法做字形替换） */
  ligatures: boolean
  localShellId: string
  /** 终端输出里检测到服务监听横幅时，弹出「转发到本机」建议 */
  suggestPortForward: boolean
  /** 端口哨兵：agent 差分发现**新出现**的监听端口时弹警告（谁开的、什么进程） */
  portSentinel: boolean
  /**
   * 输出高亮：把 IP、日志级别、error/warn 这类片段标上颜色。
   * 走的是 xterm decoration（只影响渲染，不改输出字节），全屏程序里自动不生效。
   */
  outputHighlight: boolean
  /** 性能监控面板宽度（拖左缘调整，像素） */
  monitorWidth: number
  /** 文件面板宽度（拖左缘调整，像素） */
  filePanelWidth: number
  /**
   * 本地终端默认目录：设置后新开本地终端一律从这里启动
   * （优先于「继承当前标签 cwd」和学习层；空 = 走学习层那套）
   */
  localDefaultDir: string
  /**
   * 文件面板「项目模式」的根目录：deviceKey → 绝对路径。
   * deviceKey 的生成规则见渲染层 sessions store 的 deviceKeyForSession。
   * 可选字段：老设置文件没有这个键，向后兼容天然成立。
   */
  projectRoots?: Record<string, string>
}

/**
 * 标签布局快照，重启后据此重建会话。
 *
 * ⚠️ 存在主进程（electron-store）而不是渲染进程的 localStorage：
 * 打包后渲染进程从 file:// 加载，Chromium 视其为不透明源，localStorage
 * 写入不落盘（已实测：整个 userData 里没有任何 file:// 源记录）。
 * 换成自定义协议 dox:// 同样不落盘，故一律走主进程存储。
 *
 * 只存地址与设备 id，**绝不存密码**。
 */
export interface LayoutTabSnapshot {
  kind: 'ssh' | 'local'
  title: string
  /** 用户重命名过的标题（优先级高于 title 与本地 cwd 推导） */
  customTitle?: string
  split: 'none' | 'row' | 'column'
  paneCount: number
  active: boolean
  /** 有它才能重启后自动重连 */
  savedSessionId?: string
  /** 未保存的 SSH 会话：重启后没凭证，恢复成占位标签，用它预填认证表单 */
  host?: string
  port?: number
  username?: string
  /** 标签当时的 cwd（cd 跟踪）：恢复时落回原目录，而不是回家目录 */
  cwd?: string
  /** 本地标签显式指定的 Shell（例如侧栏打开的 WSL）；缺省仍跟随全局默认 */
  localShellId?: string
}

export interface LayoutSnapshot {
  tabs: LayoutTabSnapshot[]
}

/** 内置编辑器可打开的文件大小上限（字节）。超过则只允许下载后查看 */
export const MAX_EDITABLE_BYTES = 2 * 1024 * 1024


/**
 * 远端文本文件读取结果（内置编辑器用）。
 * binary 为 true 时 content 必为空字符串 —— 二进制文件不进入编辑器。
 */
export interface RemoteFileContent {
  path: string
  content: string
  size: number
  /** 读取时的 mtime（秒），保存时回传用于检测「别人在我编辑期间改过」 */
  mtime: number
  binary: boolean
}

export type TransferDirection = 'upload' | 'download'
export type TransferStatus = 'pending' | 'active' | 'done' | 'error' | 'canceled'

export interface TransferTask {
  id: string
  sessionId: string
  /** 容器传输的目标容器（经宿主机 /tmp 中转 + docker cp）；宿主机传输为 undefined */
  containerName?: string
  direction: TransferDirection
  localPath: string
  remotePath: string
  fileName: string
  size: number
  transferred: number
  status: TransferStatus
  error?: string
}

/** 批量下载的一项（右键菜单选中多项时提交给主进程） */
export interface DownloadRequest {
  remotePath: string
  name: string
  isDir: boolean
}

/** 渲染进程拖拽文件时经 webUtils 解析出的本地文件信息 */
export interface DroppedFile {
  path: string
  name: string
  size: number
}

/** 主机指纹确认请求（known_hosts 机制） */
export interface HostKeyVerifyRequest {
  requestId: string
  host: string
  port: number
  /** SHA256:xxx 格式（OpenSSH 风格） */
  fingerprint: string
  /** status 为 changed 时带上旧指纹 */
  storedFingerprint?: string
  status: 'new' | 'changed'
}

/** trust = 信任并保存；once = 仅本次；reject = 拒绝连接 */
export type HostKeyDecision = 'trust' | 'once' | 'reject'

/** local = 本地转发（ssh -L）；remote = 远程转发（ssh -R）；socks = 动态转发（ssh -D，SOCKS5） */
export type ForwardType = 'local' | 'remote' | 'socks'

/** 端口转发规则 */
export interface ForwardRule {
  id: string
  sessionId: string
  type: ForwardType
  /** 监听地址：本地转发为本机地址，远程转发为远端绑定地址 */
  listenHost: string
  listenPort: number
  targetHost: string
  targetPort: number
  /** 容器转发：容器名（local = 本机监听/容器内拨目标，remote = 容器内监听/本机拨目标） */
  container?: string
  /**
   * 归属容器（仅展示与生命周期，**不影响数据面**）。
   * 容器标签的转发建议气泡建的是普通 SSH -L（目标 = 容器网桥 IP，不依赖
   * 容器助手），container 字段必须留空才不会被 ForwardManager 路由到隧道；
   * 但规则要算在这个容器名下 —— 面板过滤与「关标签收规则」都认这个字段。
   */
  originContainer?: string
  status: 'active' | 'error' | 'stopped'
  error?: string
}

export interface ForwardRuleInput {
  sessionId: string
  type: ForwardType
  listenPort: number
  targetHost: string
  targetPort: number
  listenHost?: string
  /** 容器转发：容器名（sessionId 是承载它的父会话，本机容器 = 'local' 哨兵）。
   *  此时 local = 本机监听/容器内拨目标，remote = 容器内监听/本机拨目标（经容器助手隧道） */
  container?: string
  /** 归属容器（展示/生命周期用，不改数据面）：容器标签的转发建议气泡走 SSH -L 时填 */
  originContainer?: string
}

/** 快捷命令片段 */
export interface CommandSnippet {
  id: string
  name: string
  /** 支持多行命令，执行时逐行发送 */
  command: string
}

/** 窗口状态。自绘标题栏要知道当前是不是最大化，好决定那枚按钮画 □ 还是 ❐ */
export interface WindowState {
  maximized: boolean
}

/** rz/sz（ZMODEM）传输用的内存文件（主进程读取后经 IPC 传给渲染进程） */
export interface ZmodemFile {
  name: string
  size: number
  data: Uint8Array
}

// ---- 容器（Docker / Podman）----

/**
 * 一个容器的摘要。
 *
 * `status` 原样保留 docker 给的文案（"Up 3 hours (healthy)"）—— 那句话本身
 * 就是信息，翻译或裁剪都只会丢东西。`state` 才是给程序判断用的。
 */
export interface ContainerInfo {
  /** 短 id（12 位）。也是容器默认的 hostname，验证脚本靠这点确认真的进了容器 */
  id: string
  /** 容器名，`docker exec` 的目标。已按 CONTAINER_TARGET_RE 校验过字符集 */
  name: string
  image: string
  status: string
  state: 'running' | 'paused' | 'exited' | 'other'
  health?: 'healthy' | 'unhealthy' | 'starting'
}

/** 容器生命周期操作（白名单之外的动作在主进程不存在入口） */
export type ContainerControlAction = 'start' | 'stop' | 'unpause' | 'remove'

/** 一个镜像（docker images 的一行） */
export interface ContainerImage {
  repository: string
  tag: string
  /** 短 id（12 位） */
  id: string
  size: string
  createdSince: string
  /** 有容器（含已停止）引用它；false 即 1Panel 口径的「未使用」 */
  inUse: boolean
}

/** docker system df 的一行（Images/Containers/Local Volumes/Build Cache） */
export interface ImageDfRow {
  type: string
  count: string
  size: string
  /** docker 原文，含百分比（"1.2GB (45%)"） */
  reclaimable: string
}

/** 镜像拉取的流式输出一行 */
export interface ImagePullEvent {
  op: 'pull'
  line: string
}

/** 一次容器列表探测的结果 */
export interface ContainerList {
  runtime: 'docker' | 'podman'
  /**
   * runtime 可执行文件的**绝对路径**。
   * 探测时补过 PATH 才解析出来，而交互式 exec 通道没有那份 PATH 补充，
   * 所以后续命令必须用这个绝对路径，不能再用裸 `docker`。
   */
  binary: string
  /** 只含运行中（与 paused）的容器 */
  containers: ContainerInfo[]
  /** 有多少个已停止的，用于「另有 N 个已停止」 */
  stoppedCount: number
  /** 容器太多被字节上限截断；此时 stoppedCount 只是下界 */
  truncated?: boolean
  /** docker 版本过旧，--format 降级过，状态信息不可用 */
  formatDowngraded?: boolean
}

/** 探测失败的原因，决定界面给哪一句话 */
export type ContainerProbeReason =
  /** 远端既没有 docker 也没有 podman */
  | 'no-binary'
  /** 没有权限访问 docker socket */
  | 'no-permission'
  /** 守护进程没跑 / socket 不可达 */
  | 'daemon-down'
  /** 容器此刻不在运行（列表与点击之间被停了） */
  | 'container-gone'
  /** exec 被 seccomp / AppArmor / 容器用户权限拒绝 */
  | 'exec-denied'
  /** 容器里没有可用的 shell（distroless / scratch） */
  | 'no-shell'
  | 'error'

/**
 * 探测结果用判别联合返回，**不抛错**。
 *
 * 「没装 docker」「没权限」都是预期内的状态，各自要有各自的界面 —— 把它们
 * 当成异常扔到 catch 里，界面就只剩一句通用的「失败了」，用户不知道该做什么。
 * （`open()` 是动作，那个才走抛错 + errorText 的既有路径。）
 */
export type ContainerProbeResult =
  | { ok: true; list: ContainerList }
  | { ok: false; reason: ContainerProbeReason; message: string; detail?: string }

export type WslDistroState = 'running' | 'stopped' | 'unknown'

/** WSL 发行版的附加信息；quiet 回退时默认标记可能未知，状态用 unknown 表达 */
export interface WslDistroInfo {
  distro: string
  isDefault?: boolean
  state: WslDistroState
}

/** 本地终端可用的 shell */
export interface LocalShellInfo {
  id: string
  name: string
  /** 是否支持 shell integration（cwd / 退出码上报） */
  integrated: boolean
  /** shell 种类（渲染层据此选引号策略等：cmd 不认 POSIX 单引号） */
  integration?: 'powershell' | 'bash' | 'zsh' | 'fish' | 'cmd' | 'none'
  /** 只有 wsl:<distro> 项才有，其他本地 Shell 不带这些语义 */
  wsl?: WslDistroInfo
}

/** 创建本地终端的参数（cols/rows 复用 TermSize） */
export interface LocalTermOptions extends TermSize {
  /** 不传则用设置里的默认 shell */
  shellId?: string
}

// ---- 进程管理（agent 0.4.0 ps_* / 宿主机 ps 命令退化）----

export interface ProcInfo {
  pid: number
  ppid: number
  user: string
  rssBytes: number
  cpuPercent: number
  memPercent: number
  command: string
}

export interface ProcListResult {
  /** agent = 瞬时差分 CPU；fallback-ps = ps 命令退化（CPU 为存活期均值） */
  via: 'agent' | 'fallback-ps'
  processes: ProcInfo[]
}

/** 路径所在文件系统的用量（statvfs / agent fs_usage） */
export interface DiskUsage {
  total: number
  used: number
  avail: number
  mount?: string
}

/** exec 静默执行的结果（argv 不经 shell） */
export interface ExecResult {
  exit_code: number
  stdout: string
  stderr: string
  timed_out: boolean
  truncated: boolean
}

// ---- AI 容量（Kimi Code / DeepSeek / GLM 配额速览）----

/** 支持的 AI 平台 */
export type AiProvider = 'kimi' | 'deepseek' | 'glm'

/** 持久化的 AI 账号（apiKey 经 safeStorage 加密落盘） */
export interface AiAccount {
  id: string
  name: string
  provider: AiProvider
  encryptedKey: string
}

/** 保存账号时渲染进程提交的表单（明文 key 仅在此次 IPC 调用中存在） */
export interface AiAccountInput {
  id?: string
  name: string
  provider: AiProvider
  /** 留空 = 保留旧 key（与密码字段同一惯例） */
  apiKey?: string
}

/**
 * 一个账号的一次查询结果。
 *
 * 三家平台的配额模型不同：Kimi 是「5 小时滚动窗 + 月额度」（旧版为周窗），
 * GLM 是「5 小时滚动窗 + 每周窗」，DeepSeek 是余额 —— 字段全部可选，界面按 provider 挑着渲染。
 */
export interface AiUsageResult {
  id: string
  name: string
  provider: AiProvider
  ok: boolean
  error?: string
  /** 套餐等级（kimi membership / glm level） */
  membership?: string
  /** 每周窗口（GLM / 旧版 Kimi）：已用/剩余百分比与重置时间 */
  weeklyUsed?: number
  weeklyRemaining?: number
  weeklyReset?: string
  /** 月额度（Kimi 编程月额度 limit_month_code）：已用/剩余百分比与重置时间 */
  monthlyUsed?: number
  monthlyRemaining?: number
  monthlyReset?: string
  /** 5 小时滚动窗（Kimi/GLM） */
  fiveHourUsed?: number
  fiveHourRemaining?: number
  fiveHourReset?: string
  /** 余额（DeepSeek） */
  currency?: string
  totalBalance?: number
  grantedBalance?: number
  toppedUpBalance?: number
  isAvailable?: boolean
  /** MCP 月度次数（GLM） */
  mcpUsed?: number
  mcpLimit?: number
  mcpRemaining?: number
}

/** 一轮全量查询的快照（主进程缓存并广播） */
export interface AiUsageSnapshot {
  fetchedAt: string
  accounts: AiUsageResult[]
}

// ---- Docker Compose 右键动作（SFTP 面板对 compose 文件直接 up/restart/down）----

export type ComposeVerb = 'up' | 'restart' | 'down'

/**
 * 一次 compose 动作的流式事件（主进程 → 渲染层底部输出抽屉）。
 * data 是输出增量；exit 是结局（canceled = 用户主动取消，不是失败）。
 */
export type ComposeRunEvent =
  | { id: string; type: 'data'; text: string }
  | { id: string; type: 'exit'; code: number; canceled: boolean }

/** dox 命令的 --cli 参数负载（主进程解析后发给渲染层；CLI 伴侣的三种动作） */
export interface CliCommandPayload {
  kind: 'focus' | 'local' | 'connect'
  /** kind=local：新标签落的目录（原生路径，已解码） */
  cwd?: string
  /** kind=connect：`[user@]host[:port]` */
  target?: string
}

// ---- 项目模式全文搜索（面板内 Ctrl/Cmd+Shift+F，对标 VS Code 全局搜索）----

/**
 * 搜索引擎：agent（dox-agent fs_search，RE2 并发遍历）→ rg（现成 ripgrep）
 * → grep（POSIX 保底）→ node（Windows 本机纯遍历兜底）。
 * 三级回退链的选择在主进程 SearchService，渲染层只拿它当徽章展示。
 */
export type SearchEngine = 'agent' | 'rg' | 'grep' | 'node'

export interface SearchMatch {
  /** 绝对路径（远端 posix / 本机原生形态）；显示相对化在渲染层做 */
  path: string
  /** 1 起始 */
  line: number
  /**
   * 匹配起始列。注意 rg/agent 给的都是**字节偏移**（多字节文本下不是字符列），
   * 只用于展示；编辑器跳转只消费 line。
   */
  col: number
  /** 匹配行预览（解析侧统一截 500 字符） */
  text: string
}

/**
 * 一次搜索的事件流（主进程 → 渲染层，全窗口广播，渲染层按 runId 过滤）。
 * match 已合批（50ms/200 条）；agent 路径一次性返回后由主进程按批重放，
 * UI 感知不到引擎差异。
 */
export type SearchEvent =
  | { runId: string; type: 'match'; matches: SearchMatch[] }
  | {
      runId: string
      type: 'done'
      engine: SearchEngine
      matchCount: number
      filesSearched: number
      elapsedMs: number
      /** 结果上限/时间预算撞线，结果不全 */
      truncated: boolean
      canceled: boolean
    }
  | { runId: string; type: 'error'; message: string; engine?: SearchEngine }

export interface SearchStartParams {
  /** 文件操作会话（容器 = 父 SSH 会话；渲染层直接传 FileExplorer 的 fsSessionId） */
  fsSessionId: string
  containerName?: string
  /** 搜索范围（绝对路径；项目模式 = 项目根） */
  root: string
  pattern: string
  isRegex: boolean
  ignoreCase: boolean
}

// ---- 应用内自动更新 ----

/** 更新状态机阶段（主进程 updater.ts 的唯一事实源，渲染层只镜像） */
export type UpdaterPhase =
  | 'idle' // 还没查过
  | 'checking'
  | 'up-to-date'
  | 'available' // 发现新版本（autoDownload 开着，随即转 downloading）
  | 'downloading'
  | 'downloaded' // 下好了，等重启安装
  | 'error'

/** 更新源：镜像优先，GitHub 兜底（见 main/updater.ts） */
export type UpdaterSource = 'mirror' | 'github'

/** 主进程 → 渲染层的更新状态快照（整体替换，不做增量） */
export interface UpdaterState {
  phase: UpdaterPhase
  /** 当前运行的版本 */
  currentVersion: string
  /** 发现/下载的新版本号 */
  version?: string
  /** downloading 时的进度 */
  percent?: number
  bytesPerSecond?: number
  transferred?: number
  total?: number
  /** phase=error 时的用户可读信息 */
  error?: string
  /** 当前生效的源 */
  source?: UpdaterSource
  /** 自动更新走不通时的手动下载地址（镜像直链或 Release 页） */
  manualUrl?: string
  /**
   * 新版本的更新内容条目（更新前展示的数据源）。来自 release 资产
   * whatsnew.json（CI 发版时上传；镜像/直连同址），拉不到就缺省 ——
   * 没notes 不阻塞更新，UI 降级成「该版本未附更新说明」。
   */
  notes?: string[]
  /** false = 此构建不支持自动更新（未打包 / 未签名的 macOS 构建） */
  supported: boolean
}
