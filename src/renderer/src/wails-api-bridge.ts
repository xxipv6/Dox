/**
 * Wails v3 desktop bridge: installs a window.api compatible with the Electron preload
 * DoxApi when the app runs inside the Go + Wails shell.
 *
 * Electron already exposes window.api via contextBridge, so this module is a no-op there.
 * In Wails, every method is marshalled as one bound call:
 *   Call.ByName('main.DoxBridge.Call', method, JSON.stringify(args))
 * and Go pushes renderer events on the single "dox:event" channel.
 */
import type { DoxApi } from '@shared/api'

interface WailsRuntime {
  Call: {
    ByName(name: string, ...args: unknown[]): Promise<unknown>
  }
  Events: {
    On(name: string, cb: (event: unknown) => void): () => void
  }
}

declare global {
  interface Window {
    __DOX_NATIVE__?: { platform?: string; windowsBuildNumber?: number }
  }
}

const BRIDGE_FN = 'main.DoxBridge.Call'
const BYTES_MARKER = '__type'
const BYTES_TYPE = 'bytes'

type AnyListener = (...args: any[]) => void

function toError(err: unknown): Error {
  if (err instanceof Error) return err
  if (typeof err === 'string') return new Error(err)
  if (err && typeof err === 'object') {
    const anyErr = err as { message?: unknown; error?: unknown }
    if (typeof anyErr.message === 'string') return new Error(anyErr.message)
    if (typeof anyErr.error === 'string') return new Error(anyErr.error)
  }
  return new Error(String(err))
}

function detectPlatform(): string {
  const ua = navigator.userAgent
  if (/Windows/i.test(ua)) return 'win32'
  if (/Mac OS X|Macintosh/i.test(ua)) return 'darwin'
  return 'linux'
}

function bytesToBase64(bytes: Uint8Array): string {
  const CHUNK = 0x8000
  let binary = ''
  for (let i = 0; i < bytes.length; i += CHUNK) {
    binary += String.fromCharCode(...bytes.subarray(i, i + CHUNK))
  }
  return btoa(binary)
}

function base64ToBytes(b64: string): Uint8Array {
  const binary = atob(b64)
  const out = new Uint8Array(binary.length)
  for (let i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i)
  return out
}

function isBinary(value: unknown): value is Uint8Array | ArrayBuffer | ArrayBufferView {
  return value instanceof Uint8Array || value instanceof ArrayBuffer || ArrayBuffer.isView(value)
}

function wrapArg(value: unknown): unknown {
  if (isBinary(value)) {
    const bytes =
      value instanceof Uint8Array
        ? value
        : value instanceof ArrayBuffer
          ? new Uint8Array(value)
          : new Uint8Array(value.buffer, value.byteOffset, value.byteLength)
    return { [BYTES_MARKER]: BYTES_TYPE, data: bytesToBase64(bytes) }
  }
  return value
}

function unwrapResult(value: unknown): unknown {
  if (Array.isArray(value)) return value.map(unwrapResult)
  if (value && typeof value === 'object') {
    const rec = value as Record<string, unknown>
    if (rec[BYTES_MARKER] === BYTES_TYPE && typeof rec['data'] === 'string') {
      return base64ToBytes(rec['data'])
    }
    const out: Record<string, unknown> = {}
    for (const key of Object.keys(rec)) out[key] = unwrapResult(rec[key])
    return out
  }
  return value
}

let reportDebug: (msg: string) => void = () => undefined

async function installWailsApi(): Promise<void> {
  // The Wails asset server exposes /native-config.json (platform + windowsBuildNumber);
  // fall back to UA detection if it is unavailable.
  let native: { platform?: string; windowsBuildNumber?: number } = window.__DOX_NATIVE__ ?? {}
  if (!native.platform) {
    try {
      const res = await fetch('/native-config.json', { cache: 'no-store' })
      if (res.ok) native = { ...((await res.json()) as typeof native), ...native }
    } catch {
      /* keep UA fallback */
    }
  }
  const platform = native.platform ?? detectPlatform()
  const windowsBuildNumber = native.windowsBuildNumber
  const runtimeUrl = '/wails/runtime.js'
  const wails = (await import(/* @vite-ignore */ runtimeUrl)) as WailsRuntime

  async function call(method: string, args: unknown[]): Promise<any> {
    let raw: unknown
    try {
      raw = await wails.Call.ByName(BRIDGE_FN, method, JSON.stringify(args.map(wrapArg)))
    } catch (err) {
      throw toError(err)
    }
    if (typeof raw !== 'string') return unwrapResult(raw)
    try {
      return unwrapResult(JSON.parse(raw))
    } catch {
      return raw
    }
  }

  const fire = (method: string, ...args: unknown[]): void => {
    void call(method, args).catch(() => undefined)
  }

  reportDebug = (msg: string): void => {
    void call('debugLog', [msg.slice(0, 500)]).catch(() => undefined)
  }

  window.addEventListener('error', (ev) => {
    reportDebug(`window.error: ${ev.message || String(ev.error ?? '')}`)
  })
  window.addEventListener('unhandledrejection', (ev) => {
    reportDebug(`unhandledrejection: ${toError(ev.reason).message}`)
  })

  const listeners = new Map<string, Set<AnyListener>>()

  function listen(channel: string, cb: (...args: any[]) => void): () => void {
    let set = listeners.get(channel)
    if (!set) {
      set = new Set()
      listeners.set(channel, set)
    }
    const fn = cb as AnyListener
    set.add(fn)
    return () => {
      set?.delete(fn)
    }
  }

  function dispatchEvent(ev: unknown): void {
    // Wails v3 wraps event payloads as { name, data }
    const payload = ev && typeof ev === 'object' && 'data' in ev ? (ev as { data: unknown }).data : ev
    if (!payload || typeof payload !== 'object') return
    const envelope = payload as { channel?: unknown; args?: unknown }
    if (typeof envelope.channel !== 'string') return
    const set = listeners.get(envelope.channel)
    if (!set || set.size === 0) return
    const rawArgs = Array.isArray(envelope.args) ? envelope.args : []
    let args: unknown[]
    if (envelope.channel === 'ssh:data' && rawArgs.length >= 2 && typeof rawArgs[1] === 'string') {
      args = [rawArgs[0], base64ToBytes(rawArgs[1]), ...rawArgs.slice(2)]
    } else {
      args = rawArgs.map(unwrapResult)
    }
    for (const cb of [...set]) {
      try {
        cb(...args)
      } catch (err) {
        console.error('[wails-bridge] listener error', err)
      }
    }
  }

  wails.Events.On('dox:event', dispatchEvent)

  const api: DoxApi = {
    // ---- SSH ----
    connect: (config, term, opts) => call('connect', [config, term, opts]),
    connectSavedSession: (id, term) => call('connectSavedSession', [id, term]),
    connectCancel: () => fire('connectCancel'),
    connectTransport: (id) => call('connectTransport', [id]),
    connectLocal: (term, shellId, cwd) => call('connectLocal', [term, shellId, cwd]),
    listLocalShells: (forceRefresh) => call('listLocalShells', [forceRefresh === true]),
    input: (id, data) => fire('input', id, data),
    resize: (id, cols, rows) => fire('resize', id, cols, rows),
    disconnect: (id) => fire('disconnect', id),
    reconnectControl: (id, action) => fire('reconnectControl', id, action),
    onData: (cb) => listen('ssh:data', cb),
    onStatus: (cb) => listen('ssh:status', cb),
    onHostKeyVerify: (cb) => listen('ssh:hostKeyVerify', cb),
    answerHostKey: (requestId, decision) => fire('answerHostKey', requestId, decision),

    // ---- settings / layout / sessions ----
    getSettings: () => call('getSettings', []),
    setSettings: async (settings) => {
      await call('setSettings', [settings])
    },
    getLayout: () => call('getLayout', []),
    setLayout: async (snapshot) => {
      await call('setLayout', [snapshot])
    },
    listSessions: () => call('listSessions', []),
    saveSession: (input) => call('saveSession', [input]),
    deleteSession: async (id) => {
      await call('deleteSession', [id])
    },

    // ---- SFTP ----
    sftpList: (sessionId, dir, containerName) => call('sftpList', [sessionId, dir, containerName]),
    sftpRealpath: (sessionId, path, containerName) => call('sftpRealpath', [sessionId, path, containerName]),
    sftpStat: (sessionId, path, containerName) => call('sftpStat', [sessionId, path, containerName]),
    sftpMkdir: (sessionId, path, containerName) => call('sftpMkdir', [sessionId, path, containerName]),
    sftpRename: (sessionId, from, to, containerName) => call('sftpRename', [sessionId, from, to, containerName]),
    sftpDelete: (sessionId, path, isDir, containerName) =>
      call('sftpDelete', [sessionId, path, isDir, containerName]),
    sftpDeleteMany: (sessionId, targets, containerName) =>
      call('sftpDeleteMany', [sessionId, targets, containerName]),
    sftpCopyWithin: (sessionId, sources, destDir) => call('sftpCopyWithin', [sessionId, sources, destDir]),
    sftpReadText: (sessionId, path, containerName) => call('sftpReadText', [sessionId, path, containerName]),
    sftpWriteText: (sessionId, path, content, expectedMtime, containerName) =>
      call('sftpWriteText', [sessionId, path, content, expectedMtime, containerName]),

    // ---- containers ----
    listContainers: (parentSessionId, chain) => call('listContainers', [parentSessionId, chain]),
    connectContainer: (parentSessionId, containerName, term, chain) =>
      call('connectContainer', [parentSessionId, containerName, term, chain]),
    connectContainerLogs: (parentSessionId, containerName, term, chain) =>
      call('connectContainerLogs', [parentSessionId, containerName, term, chain]),
    controlContainer: (parentSessionId, containerName, action, chain) =>
      call('controlContainer', [parentSessionId, containerName, action, chain]),
    containerIp: (parentSessionId, containerName) => call('containerIp', [parentSessionId, containerName]),
    containerListeners: (parentSessionId, containerName) =>
      call('containerListeners', [parentSessionId, containerName]),
    containerImages: (parentSessionId) => call('containerImages', [parentSessionId]),
    containerImageDf: (parentSessionId) => call('containerImageDf', [parentSessionId]),
    containerImagePull: (parentSessionId, ref) => call('containerImagePull', [parentSessionId, ref]),
    containerImagePullCancel: (parentSessionId) => call('containerImagePullCancel', [parentSessionId]),
    containerImageRemove: (parentSessionId, ids, force) =>
      call('containerImageRemove', [parentSessionId, ids, force]),
    containerImagePrune: (parentSessionId, all) => call('containerImagePrune', [parentSessionId, all]),
    containerBuilderPrune: (parentSessionId) => call('containerBuilderPrune', [parentSessionId]),
    containerImageSave: (parentSessionId, ref) => call('containerImageSave', [parentSessionId, ref]),
    containerImageSaveLocal: (ref, outPath) => call('containerImageSaveLocal', [ref, outPath]),
    onContainerImageEvent: (cb) => listen('container:imageEvent', cb),

    // ---- transfers ----
    pickUpload: (sessionId, remoteDir, containerName) =>
      call('pickUpload', [sessionId, remoteDir, containerName]),
    enqueueDropped: (sessionId, remoteDir, files, containerName) =>
      call('enqueueDropped', [sessionId, remoteDir, files, containerName]),
    download: (sessionId, remotePath, fileName, containerName) =>
      call('download', [sessionId, remotePath, fileName, containerName]),
    downloadDir: (sessionId, remotePath, containerName) =>
      call('downloadDir', [sessionId, remotePath, containerName]),
    downloadMany: (sessionId, items, containerName) => call('downloadMany', [sessionId, items, containerName]),
    transferDownloadTo: (sessionId, items, localDir) =>
      call('transferDownloadTo', [sessionId, items, localDir]),
    transferServerCopy: (srcSessionId, paths, dstSessionId, dstDir, allowP2p) =>
      call('transferServerCopy', [srcSessionId, paths, dstSessionId, dstDir, allowP2p]),
    sftpArchive: (sessionId, paths, containerName) => call('sftpArchive', [sessionId, paths, containerName]),
    remoteListeners: (sessionId) => call('remoteListeners', [sessionId]),

    // ---- agent / processes ----
    agentStatus: (sessionId, containerName, fresh) => call('agentStatus', [sessionId, containerName, fresh]),
    agentInstall: (sessionId, containerName) => call('agentInstall', [sessionId, containerName]),
    agentUninstall: (sessionId, containerName) => call('agentUninstall', [sessionId, containerName]),
    agentWatchPorts: (sessionId, containerName) => call('agentWatchPorts', [sessionId, containerName]),
    agentUnwatchPorts: (sessionId, containerName) => call('agentUnwatchPorts', [sessionId, containerName]),
    onAgentPorts: (cb) => listen('agent:ports', cb),
    agentWatchStats: (sessionId, containerName) => call('agentWatchStats', [sessionId, containerName]),
    agentUnwatchStats: (sessionId, containerName) => call('agentUnwatchStats', [sessionId, containerName]),
    agentFsHold: (sessionId, containerName) => call('agentFsHold', [sessionId, containerName]),
    agentFsRelease: (sessionId, containerName) => call('agentFsRelease', [sessionId, containerName]),
    agentWatchFs: (sessionId, containerName, dirs) => call('agentWatchFs', [sessionId, containerName, dirs]),
    agentUnwatchFs: (sessionId, containerName) => call('agentUnwatchFs', [sessionId, containerName]),
    agentUpdateFsWatch: (sessionId, containerName, dirs) =>
      call('agentUpdateFsWatch', [sessionId, containerName, dirs]),
    localFsWatch: (sessionId, dirs) => call('localFsWatch', [sessionId, dirs]),
    onAgentFsEvent: (cb) => listen('agent:fsEvent', cb),
    agentCall: (sessionId, containerName, method, params) =>
      call('agentCall', [sessionId, containerName, method, params]),
    procList: (sessionId, containerName) => call('procList', [sessionId, containerName]),
    procKill: (sessionId, pid, signal, containerName) =>
      call('procKill', [sessionId, pid, signal, containerName]),
    sftpDiskUsage: (sessionId, path, containerName) => call('sftpDiskUsage', [sessionId, path, containerName]),
    onAgentStats: (cb) => listen('agent:stats', cb),
    listTransfers: () => call('listTransfers', []),
    cancelTransfer: async (id) => {
      await call('cancelTransfer', [id])
    },
    clearFinishedTransfers: async () => {
      await call('clearFinishedTransfers', [])
    },
    cancelAllTransfers: async () => {
      await call('cancelAllTransfers', [])
    },
    onTransferUpdate: (cb) => listen('transfer:update', cb),

    getPathForFile: (file) => (file as File & { path?: string }).path ?? '',
    onFilesDropped: (cb) => listen('files-dropped', cb),

    // ---- forwards ----
    listForwards: () => call('listForwards', []),
    addForward: (input) => call('addForward', [input]),
    removeForward: async (id) => {
      await call('removeForward', [id])
    },
    removeContainerForwards: async (sessionId, container) => {
      await call('removeContainerForwards', [sessionId, container])
    },
    onForwardUpdate: (cb) => listen('forward:update', cb),

    // ---- snippets ----
    listSnippets: () => call('listSnippets', []),
    saveSnippet: (input) => call('saveSnippet', [input]),
    deleteSnippet: async (id) => {
      await call('deleteSnippet', [id])
    },

    // ---- dialogs / shell / clipboard ----
    pickDirectory: (title) => call('pickDirectory', [title]),
    openExternal: async (url) => {
      await call('openExternal', [url])
    },
    revealItem: async (path) => {
      await call('revealItem', [path])
    },
    openPath: async (path) => {
      await call('openPath', [path])
    },
    writeClipboardText: async (text) => {
      await call('writeClipboardText', [text])
    },
    readClipboardText: () => call('readClipboardText', []),

    // ---- CLI companion ----
    cliInstall: () => call('cliInstall', []),
    cliStatus: () => call('cliStatus', []),
    cliCommandReady: () => {
      const root = document.querySelector('#app')
      const info = {
        platform,
        title: document.title,
        hasApp: Boolean(root && root.firstElementChild),
        appChildren: root ? root.children.length : 0,
        href: location.href,
        readyAt: Date.now()
      }
      void call('cliCommandReady', [info]).catch((err) => {
        console.error('[wails-bridge] cliCommandReady failed', err)
      })
    },
    onCliCommand: (cb) => listen('cli:command', cb),
    pickAndReadFiles: () => call('pickAndReadFiles', []),
    writeReceivedFile: (dir, name, data) => call('writeReceivedFile', [dir, name, data]),

    // ---- custom titlebar ----
    platform,
    windowsBuildNumber,
    windowMinimize: () => fire('windowMinimize'),
    windowToggleMaximize: () => fire('windowToggleMaximize'),
    windowClose: () => fire('windowClose'),
    windowIsMaximized: () => call('windowIsMaximized', []),
    onWindowState: (cb) => listen('window:state', cb),
    onMenuCloseTab: (cb) => listen('menu:closeTab', cb),

    // ---- AI accounts ----
    aiAccountList: () => call('aiAccountList', []),
    aiAccountSave: async (input) => {
      await call('aiAccountSave', [input])
    },
    aiAccountDelete: async (id) => {
      await call('aiAccountDelete', [id])
    },
    aiUsageGet: () => call('aiUsageGet', []),
    aiUsageRefresh: () => call('aiUsageRefresh', []),
    onAiUsageUpdate: (cb) => listen('ai:usageUpdate', cb),

    // ---- compose ----
    composeRun: (sessionId, filePath, verb, containerName) =>
      call('composeRun', [sessionId, filePath, verb, containerName]),
    composeCancel: (runId) => fire('composeCancel', runId),
    onComposeEvent: (cb) => listen('compose:event', cb),

    // ---- search ----
    searchStart: (params) => call('searchStart', [params]),
    searchCancel: (runId) => fire('searchCancel', runId),
    onSearchEvent: (cb) => listen('search:event', cb),

    // ---- updater ----
    updaterGetState: () => call('updaterGetState', []),
    updaterCheck: async () => {
      await call('updaterCheck', [])
    },
    updaterQuitAndInstall: () => fire('updaterQuitAndInstall'),
    onUpdaterEvent: (cb) => listen('updater:event', cb),
    bundleIntegrityCheck: () => call('bundleIntegrityCheck', [])
  }

  window.api = api
}

if (!window.api) {
  await installWailsApi()
}

export {}