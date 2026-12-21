package desktop

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/xxipv6/Dox/internal/agent"
	"github.com/xxipv6/Dox/internal/cli"
	"github.com/xxipv6/Dox/internal/container"
	"github.com/xxipv6/Dox/internal/forward"
	"github.com/xxipv6/Dox/internal/localfs"
	"github.com/xxipv6/Dox/internal/localpty"
	"github.com/xxipv6/Dox/internal/search"
	"github.com/xxipv6/Dox/internal/secrets"
	"github.com/xxipv6/Dox/internal/sshsvc"
	"github.com/xxipv6/Dox/internal/store"
	"github.com/xxipv6/Dox/internal/transfer"
	"github.com/xxipv6/Dox/internal/urlpolicy"
)

// appVersion must track package.json "version".
const appVersion = "0.2.9"

const maxZmodemFileBytes = 256 * 1024 * 1024

// DoxBridge is the single bound service exposed to the renderer.
// Every DoxApi call is marshalled over Call(method, argsJSON) so the renderer keeps
// using the existing window.api surface without generated bindings or channel churn.
type DoxBridge struct {
	app    *application.App
	window *application.WebviewWindow

	st    *store.Dir
	sec   *secrets.Store
	local *localpty.Manager
	paths *localfs.Resolver
	watch *localfs.Watcher
	ai    *aiUsageService
	ssh   *sshsvc.Manager
	tr    *transfer.Manager
	fw    *forward.Manager
	ct    *container.Manager
	ag    *agent.Manager
	se    *search.Manager
	cm    *composeManager
	up    *updaterService
	arch  *archiveHub

	agentAMD64   []byte
	agentARM64   []byte
	agentVersion string

	startedAt time.Time

	// eventSink observes emitted events in tests where no Wails app exists.
	eventMu    sync.RWMutex
	eventSink  func(channel string, args ...any)
	runtimeAt  time.Time
	readyAt    time.Time
	readyInfo  json.RawMessage
	smoke      bool
	smokePath  string
	smokeDone  bool
	bootArgs   []string
	bootUsed   bool
	rendererOK bool
	cliPending []cli.Command

	mu         sync.Mutex
	calls      map[string]int
	callOrder  []string
	dataEvents int
	dataBytes  int64
	statusEv   int
	logs       []string
	quitFn     func()
}

// AgentAssets carries the embedded dox-agent binaries injected by package main.
type AgentAssets struct {
	AMD64   []byte
	ARM64   []byte
	Version string
}

func NewBridge(st *store.Dir, sec *secrets.Store, startedAt time.Time, scripts localpty.Scripts, assets AgentAssets) *DoxBridge {
	if sec != nil {
		st.SetCipher(sec)
	}
	b := &DoxBridge{
		st:           st,
		sec:          sec,
		startedAt:    startedAt,
		agentAMD64:   assets.AMD64,
		agentARM64:   assets.ARM64,
		agentVersion: strings.TrimSpace(assets.Version),
		calls:        map[string]int{},
		smoke:        os.Getenv("DOX_DESKTOP_SMOKE") == "1",
	}
	b.smokePath = os.Getenv("DOX_DESKTOP_SMOKE_REPORT")
	if b.smokePath == "" {
		b.smokePath = filepath.Join(os.TempDir(), "dox-desktop-smoke.json")
	}
	b.arch = newArchiveHub(b)
	b.ai = &aiUsageService{st: st, emit: func(snap aiUsageSnapshot) { b.emit("ai:usageUpdate", snap) }}
	b.ai.start()
	b.up = newUpdaterService(func(st updaterState) { b.emit("updater:event", st) }, st.Path(""))
	b.up.start()
	b.local = localpty.NewManagerWithScripts(b.onLocalEvent, scripts)
	b.paths = localfs.NewResolver(b.local.WSLDistro, nil)
	b.watch = localfs.NewWatcher(b.paths, func(sessionID string, ev localfs.WatchEvent) {
		b.emit("agent:fsEvent", sessionID, nil, map[string]any{"event": "fs", "dirs": ev.Dirs})
	})
	resolve := func(id string) (sshsvc.Config, error) {
		conn, err := st.ResolveConnection(id)
		if err != nil {
			return sshsvc.Config{}, err
		}
		return sshsvc.Config{
			Host: conn.Host, Port: conn.Port, Username: conn.Username,
			AuthType: conn.AuthType, Password: conn.Password,
			PrivateKeyPath: conn.PrivateKeyPath, Passphrase: conn.Passphrase,
			JumpHostID: conn.JumpHostID,
		}, nil
	}
	b.ssh = sshsvc.NewManager(b.emit, resolve, st)
	b.ct = container.NewManager(container.Options{
		GetClient: b.ssh.Client,
		EmitImage: func(sessionID string, ev map[string]any) {
			b.emit("container:imageEvent", sessionID, ev)
		},
	})
	b.ag = agent.NewManager(agent.Options{
		Emit:         b.emit,
		GetClient:    b.ssh.Client,
		Assets:       map[string][]byte{"amd64": assets.AMD64, "arm64": assets.ARM64},
		BundledVer:   b.agentVersion,
		LocalRuntime: container.LocalRuntime,
		ContainerBin: func(sid string) string { return b.ct.BinaryFor(sid) },
		GetSFTP:      b.ssh.SFTP,
	})
	b.se = search.NewManager(search.Options{
		GetClient:  b.ssh.Client,
		Agent:      agentSearchAdapter{b: b},
		IsLocal:    isLocalID,
		IsWsl:      b.paths.IsWSL,
		ToNative:   func(sessionID, logical string) string { return b.paths.ToNative(sessionID, logical) },
		FromNative: func(sessionID, native string) string { return b.paths.FromNative(sessionID, native) },
		Emit:       func(ev map[string]any) { b.emit("search:event", ev) },
	})
	b.cm = newComposeManager()
	b.tr = transfer.NewManager(transfer.Options{
		Emit:      func(tasks []transfer.Task) { b.emit("transfer:update", tasks) },
		GetSFTP:   b.ssh.SFTP,
		GetClient: b.ssh.Client,
		IsLocal:   isLocalID,
		IsWsl:     b.paths.IsWSL,
		ToNative: func(sessionID, logical string) (string, error) {
			if b.paths.IsWSL(sessionID) {
				return b.paths.ToNative(sessionID, logical), nil
			}
			return logical, nil
		},
		LogicalJoin: func(sessionID string, elem ...string) string {
			if b.paths.IsWSL(sessionID) {
				return pathJoin(elem...)
			}
			return filepath.Join(elem...)
		},
		P2PTarget: func(sessionID string) *transfer.P2PTarget {
			t := b.ssh.Target(sessionID)
			if t == nil {
				return nil
			}
			return &transfer.P2PTarget{Host: t.Host, Port: t.Port, Username: t.Username}
		},
	})
	b.fw = forward.NewManager(forward.Options{
		GetClient: b.ssh.Client,
		Emit:      func(rules []forward.Rule) { b.emit("forward:update", rules) },
		Tunnel:    agentTunnelAdapter{b: b},
	})
	b.ssh.SetLifecycleHooks(
		func(id string) {
			b.se.CancelBySession(id)
			b.ssh.StopContainersBySession(id)
			b.ct.ClearSession(id)
			b.fw.StopBySession(id)
			b.ag.Invalidate(id)
		},
		func(id string) {
			b.fw.RestartBySession(id)
			b.ag.Rebuild(id)
		},
	)
	return b
}

func (b *DoxBridge) onLocalEvent(channel string, args ...any) {
	b.mu.Lock()
	switch channel {
	case "ssh:data":
		b.dataEvents++
		if len(args) == 2 {
			if s, ok := args[1].(string); ok {
				b.dataBytes += int64(len(s)) * 3 / 4
			}
		}
	case "ssh:status":
		b.statusEv++
	}
	b.mu.Unlock()
	b.emit(channel, args...)
}

func (b *DoxBridge) setEventSink(fn func(channel string, args ...any)) {
	b.eventMu.Lock()
	b.eventSink = fn
	b.eventMu.Unlock()
}

// emit pushes a renderer-visible event on the single "dox:event" envelope.
func (b *DoxBridge) emit(channel string, args ...any) {
	if args == nil {
		args = []any{}
	}
	b.eventMu.RLock()
	sink := b.eventSink
	b.eventMu.RUnlock()
	if sink != nil {
		sink(channel, args...)
	}
	if b.app == nil {
		return
	}
	b.app.Event.Emit("dox:event", map[string]any{"channel": channel, "args": args})
}

func (b *DoxBridge) focusWindow() {
	b.mu.Lock()
	w := b.window
	b.mu.Unlock()
	if w == nil {
		return
	}
	w.Restore()
	w.Focus()
}

func (b *DoxBridge) handleSecondInstance(data application.SecondInstanceData) {
	cmd := cli.ParseArgv(data.Args)
	if cmd == nil {
		cmd = &cli.Command{Kind: "focus"}
	}
	b.enqueueCli(*cmd)
}

func (b *DoxBridge) enqueueCli(cmd cli.Command) {
	b.mu.Lock()
	if !b.rendererOK {
		b.cliPending = append(b.cliPending, cmd)
		b.mu.Unlock()
		return
	}
	b.mu.Unlock()
	b.deliverCli(cmd)
}

func (b *DoxBridge) deliverCli(cmd cli.Command) {
	payload := map[string]any{"kind": cmd.Kind}
	if cmd.Cwd != "" {
		payload["cwd"] = cmd.Cwd
	}
	if cmd.Target != "" {
		payload["target"] = cmd.Target
	}
	b.focusWindow()
	b.emit("cli:command", payload)
}

func (b *DoxBridge) setBootArgs(args []string) {
	b.mu.Lock()
	b.bootArgs = append([]string(nil), args...)
	b.mu.Unlock()
}

func (b *DoxBridge) flushCli(info json.RawMessage) {
	b.mu.Lock()
	firstReady := !b.rendererOK
	b.rendererOK = true
	pending := append([]cli.Command(nil), b.cliPending...)
	b.cliPending = nil
	var boot *cli.Command
	if !b.bootUsed {
		b.bootUsed = true
		boot = cli.ParseArgv(b.bootArgs)
	}
	if firstReady {
		b.readyAt = time.Now()
		if len(info) > 0 && json.Valid(info) {
			b.readyInfo = append(json.RawMessage(nil), info...)
		}
	}
	smoke := b.smoke && firstReady && !b.smokeDone
	if smoke {
		b.smokeDone = true
	}
	b.mu.Unlock()

	// Renderer reload/HMR: the old page's local PTYs and watches have no owner anymore.
	if !firstReady {
		b.local.Reset()
		if b.watch != nil {
			b.watch.Reset()
		}
	}

	for _, cmd := range pending {
		b.deliverCli(cmd)
	}
	if boot != nil {
		b.deliverCli(*boot)
	}
	if smoke {
		go b.finishSmoke()
	}
}

func (b *DoxBridge) finishSmoke() {
	delay := 2500 * time.Millisecond
	if v := os.Getenv("DOX_DESKTOP_SMOKE_WAIT_MS"); v != "" {
		var ms int
		if _, err := fmt.Sscanf(v, "%d", &ms); err == nil && ms > 0 && ms < 60000 {
			delay = time.Duration(ms) * time.Millisecond
		}
	}
	time.Sleep(delay)

	shells := b.local.ListShells(false)
	active := b.local.ActiveSessions()
	b.mu.Lock()
	report := map[string]any{
		"ok":               b.readyAt.After(b.startedAt),
		"pid":              os.Getpid(),
		"platform":         PlatformName(),
		"version":          appVersion,
		"userDataDir":      store.UserDataDir(),
		"startedAt":        b.startedAt.Format(time.RFC3339Nano),
		"runtimeReadyMs":   msSince(b.startedAt, b.runtimeAt),
		"uiReadyMs":        msSince(b.startedAt, b.readyAt),
		"sinceStartMs":     time.Since(b.startedAt).Milliseconds(),
		"readyInfo":        b.readyInfo,
		"calls":            cloneIntMap(b.calls),
		"callOrder":        append([]string(nil), firstN(b.callOrder, 120)...),
		"shells":           shells,
		"activeLocalCount": len(active),
		"sshDataEvents":    b.dataEvents,
		"sshDataBytes":     b.dataBytes,
		"statusEvents":     b.statusEv,
		"logs":             append([]string(nil), b.logs...),
	}
	b.mu.Unlock()
	if err := writeFileAtomic(b.smokePath, prettyJSON(report)); err != nil {
		fmt.Fprintln(os.Stderr, "write smoke report:", err)
	}
	if b.app != nil {
		b.app.Quit()
	}
}

func msSince(start, end time.Time) int64 {
	if end.IsZero() {
		return -1
	}
	return end.Sub(start).Milliseconds()
}

func cloneIntMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func firstN(in []string, n int) []string {
	if len(in) <= n {
		return in
	}
	return in[:n]
}

func (b *DoxBridge) shutdown() {
	if b.local != nil {
		b.local.CloseAll()
	}
	if b.watch != nil {
		b.watch.Close()
	}
	if b.ssh != nil {
		b.ssh.DisconnectAll()
	}
	if b.tr != nil {
		b.tr.Close()
	}
	if b.fw != nil {
		b.fw.Close()
	}
	if b.ag != nil {
		b.ag.Close()
	}
	if b.se != nil {
		b.se.Close()
	}
	if b.cm != nil {
		b.cm.Close()
	}
	if b.ai != nil {
		b.ai.Close()
	}
	if b.up != nil {
		b.up.Close()
	}
}

// Call is the single bound RPC entrypoint: Call(method, argsJSON) -> resultJSON.
func (b *DoxBridge) Call(method string, argsJSON string) (string, error) {
	b.mu.Lock()
	b.calls[method]++
	if len(b.callOrder) < 200 {
		b.callOrder = append(b.callOrder, method)
	}
	b.mu.Unlock()

	if argsJSON == "" {
		argsJSON = "[]"
	}
	var args []json.RawMessage
	if err := json.Unmarshal([]byte(argsJSON), &args); err != nil {
		return "", fmt.Errorf("参数解析失败（%s）: %w", method, err)
	}
	return b.dispatch(method, args)
}

func (b *DoxBridge) dispatch(method string, args []json.RawMessage) (string, error) {
	switch method {
	// ---- settings / layout / sessions / snippets ----
	case "getSettings":
		raw, err := b.st.GetSettings()
		if err != nil {
			return "", err
		}
		if raw == nil {
			return "null", nil
		}
		return string(raw), nil
	case "setSettings":
		raw, err := argRequired(args, 0)
		if err != nil {
			return "", err
		}
		compact, err := compactJSON(raw)
		if err != nil {
			return "", err
		}
		if err := b.st.SetSettings(compact); err != nil {
			return "", err
		}
		b.applyWindowTheme(compact)
		return "null", nil
	case "getLayout":
		raw, err := b.st.GetLayout()
		if err != nil {
			return "", err
		}
		if raw == nil {
			return "null", nil
		}
		return string(raw), nil
	case "setLayout":
		raw, err := argRequired(args, 0)
		if err != nil {
			return "", err
		}
		compact, err := compactJSON(raw)
		if err != nil {
			return "", err
		}
		if err := b.st.SetLayout(compact); err != nil {
			return "", err
		}
		return "null", nil
	case "listSessions":
		list, err := b.st.ListSessions()
		if err != nil {
			return "", err
		}
		return jsonString(list)
	case "saveSession":
		raw, err := argRequired(args, 0)
		if err != nil {
			return "", err
		}
		var input store.SaveSessionInput
		if err := json.Unmarshal(raw, &input); err != nil {
			return "", fmt.Errorf("保存会话参数无效: %w", err)
		}
		saved, err := b.st.SaveSession(input)
		if err != nil {
			return "", err
		}
		return jsonString(saved)
	case "deleteSession":
		id, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		if err := b.st.DeleteSession(id); err != nil {
			return "", err
		}
		return "null", nil
	case "listSnippets":
		list, err := b.st.ListSnippets()
		if err != nil {
			return "", err
		}
		return jsonString(list)
	case "saveSnippet":
		raw, err := argRequired(args, 0)
		if err != nil {
			return "", err
		}
		var input store.CommandSnippet
		if err := json.Unmarshal(raw, &input); err != nil {
			return "", fmt.Errorf("保存片段参数无效: %w", err)
		}
		saved, err := b.st.SaveSnippet(input)
		if err != nil {
			return "", err
		}
		return jsonString(saved)
	case "deleteSnippet":
		id, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		if err := b.st.DeleteSnippet(id); err != nil {
			return "", err
		}
		return "null", nil

	// ---- local / remote file operations ----
	case "sftpList":
		return b.sftpList(args)
	case "sftpRealpath":
		return b.sftpRealpath(args)
	case "sftpStat":
		return b.sftpStat(args)
	case "sftpMkdir":
		return b.sftpMkdir(args)
	case "sftpRename":
		return b.sftpRename(args)
	case "sftpDelete":
		return b.sftpDelete(args)
	case "sftpDeleteMany":
		return b.sftpDeleteMany(args)
	case "sftpCopyWithin":
		return b.sftpCopyWithin(args)
	case "sftpReadText":
		return b.sftpReadText(args)
	case "sftpWriteText":
		return b.sftpWriteText(args)
	case "sftpDiskUsage":
		return b.sftpDiskUsage(args)
	case "sftpArchive":
		return b.sftpArchive(args)
	case "localFsWatch":
		sessionID, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		dirs, err := argStringSlice(args, 1)
		if err != nil {
			return "", err
		}
		b.watch.SetDirs(sessionID, dirs)
		return "null", nil

	// ---- local terminal ----
	case "listLocalShells":
		force := argBool(args, 0)
		return jsonString(b.local.ListShells(force))
	case "connectLocal":
		term, err := argTerm(args, 0)
		if err != nil {
			return "", err
		}
		shellID, _ := argString(args, 1)
		cwd, _ := argString(args, 2)
		id, err := b.local.Connect(term.Cols, term.Rows, shellID, cwd)
		if err != nil {
			return "", err
		}
		return jsonString(id)
	case "input":
		id, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		data, err := argBytes(args, 1)
		if err != nil {
			return "", err
		}
		// container- ids can belong to either the local PTY manager (docker exec
		// launched locally) or the SSH manager (docker exec over SSH); both ignore
		// unknown ids, so fan out to whichever owns the session.
		if strings.HasPrefix(id, localpty.LocalIDPrefix) || strings.HasPrefix(id, "container-") {
			b.local.Write(id, data)
		}
		if !strings.HasPrefix(id, localpty.LocalIDPrefix) {
			b.ssh.Write(id, data)
		}
		return "null", nil
	case "resize":
		id, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		cols, err := argInt(args, 1)
		if err != nil {
			return "", err
		}
		rows, err := argInt(args, 2)
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(id, localpty.LocalIDPrefix) || strings.HasPrefix(id, "container-") {
			b.local.Resize(id, cols, rows)
		}
		if !strings.HasPrefix(id, localpty.LocalIDPrefix) {
			b.ssh.Resize(id, cols, rows)
		}
		return "null", nil
	case "disconnect":
		id, _ := argString(args, 0)
		if strings.HasPrefix(id, localpty.LocalIDPrefix) || strings.HasPrefix(id, "container-") {
			b.local.Close(id)
		}
		if !strings.HasPrefix(id, localpty.LocalIDPrefix) {
			b.ssh.Disconnect(id)
		}
		return "null", nil
	case "reconnectControl":
		id, _ := argString(args, 0)
		action, _ := argString(args, 1)
		if !strings.HasPrefix(id, localpty.LocalIDPrefix) && !strings.HasPrefix(id, "container-") {
			b.ssh.ReconnectControl(id, action)
		}
		return "null", nil
	case "connectCancel":
		b.ssh.CancelConnects()
		return "null", nil
	case "answerHostKey":
		rid, _ := argString(args, 0)
		decision, _ := argString(args, 1)
		b.ssh.AnswerHostKey(rid, decision)
		return "null", nil
	case "connect":
		return b.sshConnect(args)
	case "connectSavedSession":
		return b.sshConnectSaved(args)
	case "connectTransport":
		return b.sshConnectTransport(args)
	case "remoteListeners":
		id, _ := argString(args, 0)
		return jsonString(b.ssh.RemoteListeners(id))

	// ---- window ----
	case "windowMinimize":
		if w := b.getWindow(); w != nil {
			w.Minimise()
		}
		return "null", nil
	case "windowToggleMaximize":
		if w := b.getWindow(); w != nil {
			if w.IsMaximised() {
				w.UnMaximise()
			} else {
				w.Maximise()
			}
		}
		return "null", nil
	case "windowClose":
		if w := b.getWindow(); w != nil {
			w.Close()
		}
		return "null", nil
	case "windowIsMaximized":
		return jsonString(b.getWindow() != nil && b.getWindow().IsMaximised())

	// ---- clipboard / external / dialogs ----
	case "writeClipboardText":
		text, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		if b.app == nil || !b.app.Clipboard.SetText(text) {
			return "", errors.New("写入系统剪贴板失败")
		}
		return "null", nil
	case "readClipboardText":
		if b.app == nil {
			return jsonString("")
		}
		text, _ := b.app.Clipboard.Text()
		return jsonString(text)
	case "openExternal":
		raw, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		if !urlpolicy.Allowed(raw) {
			return "", fmt.Errorf("拒绝打开非 HTTP(S) 链接: %s", raw)
		}
		if b.app == nil {
			return "", errors.New("应用尚未就绪")
		}
		if err := b.app.Browser.OpenURL(raw); err != nil {
			return "", err
		}
		return "null", nil
	case "revealItem":
		p, err := argString(args, 0)
		if err != nil || p == "" {
			return "", errors.New("路径为空")
		}
		if err := revealItem(p); err != nil {
			return "", err
		}
		return "null", nil
	case "openPath":
		p, err := argString(args, 0)
		if err != nil || p == "" {
			return "", errors.New("路径为空")
		}
		if b.app == nil {
			return "", errors.New("应用尚未就绪")
		}
		if err := b.app.Browser.OpenFile(p); err != nil {
			return "", err
		}
		return "null", nil
	case "pickDirectory":
		title, _ := argString(args, 0)
		return b.pickDirectory(title)
	case "pickAndReadFiles":
		return b.pickAndReadFiles()
	case "writeReceivedFile":
		return b.writeReceivedFile(args)

	// ---- CLI ----
	case "cliCommandReady":
		var info json.RawMessage
		if len(args) > 0 && len(args[0]) > 0 && string(args[0]) != "null" {
			info = args[0]
		}
		b.flushCli(info)
		return "null", nil
	case "cliStatus":
		return b.cliStatus()
	case "cliInstall":
		return b.cliInstall()

	// ---- staged feature surfaces (empty state until later phases) ----
	case "pickUpload":
		return b.transferPickUpload(args)
	case "enqueueDropped":
		return b.transferEnqueueDropped(args)
	case "download":
		return b.transferDownload(args)
	case "downloadDir":
		return b.transferDownloadDir(args)
	case "downloadMany":
		return b.transferDownloadMany(args)
	case "transferDownloadTo":
		return b.transferDownloadTo(args)
	case "transferServerCopy":
		return b.transferServerCopy(args)
	case "listTransfers":
		return jsonString(b.tr.List())
	case "cancelTransfer":
		id, _ := argString(args, 0)
		b.tr.Cancel(id)
		return "null", nil
	case "clearFinishedTransfers":
		b.tr.ClearFinished()
		return "null", nil
	case "cancelAllTransfers":
		b.tr.CancelAll()
		return "null", nil
	case "listForwards":
		return jsonString(b.fw.List())
	case "addForward":
		return b.addForward(args)
	case "removeForward":
		id, _ := argString(args, 0)
		b.fw.Remove(id)
		return "null", nil
	case "removeContainerForwards":
		sessionID, _ := argString(args, 0)
		container, _ := argString(args, 1)
		b.fw.RemoveByContainer(sessionID, container)
		return "null", nil
	case "removeContainer":
		return b.removeContainer(args)
	case "aiUsageRefresh":
		return b.aiUsageRefresh()
	case "aiAccountList":
		list, err := b.st.ListAIAccounts()
		if err != nil {
			return "", err
		}
		return jsonString(list)
	case "aiAccountSave":
		raw, err := argRequired(args, 0)
		if err != nil {
			return "", err
		}
		var input store.SaveAIAccountInput
		if err := json.Unmarshal(raw, &input); err != nil {
			return "", fmt.Errorf("保存 AI 账号参数无效: %w", err)
		}
		if _, err := b.st.SaveAIAccount(input); err != nil {
			return "", err
		}
		b.refreshAI()
		return "null", nil
	case "aiAccountDelete":
		id, err := argString(args, 0)
		if err != nil {
			return "", err
		}
		if err := b.st.DeleteAIAccount(id); err != nil {
			return "", err
		}
		b.refreshAI()
		return "null", nil
	case "aiUsageGet":
		return b.aiUsageGet()
	case "updaterGetState":
		return b.updaterGetState()
	case "updaterCheck":
		return b.updaterCheck()
	case "updaterQuitAndInstall":
		return b.updaterQuitAndInstall()
	case "bundleIntegrityCheck":
		return b.bundleIntegrityCheck()
	// ---- container ----
	case "listContainers":
		return b.listContainers(args)
	case "connectContainer":
		return b.connectContainer(args)
	case "connectContainerLogs":
		return b.connectContainerLogs(args)
	case "controlContainer":
		return b.controlContainer(args)
	case "containerIp":
		return b.containerIp(args)
	case "containerListeners":
		return b.containerListeners(args)
	case "containerImages":
		return b.containerImages(args)
	case "containerImageDf":
		return b.containerImageDf(args)
	case "containerImagePull":
		return b.containerImagePull(args)
	case "containerImagePullCancel":
		return b.containerImagePullCancel(args)
	case "containerImageRemove":
		return b.containerImageRemove(args)
	case "containerImagePrune":
		return b.containerImagePrune(args)
	case "containerBuilderPrune":
		return b.containerBuilderPrune(args)
	case "containerImageSave":
		return b.containerImageSave(args)
	case "containerImageSaveLocal":
		return b.containerImageSaveLocal(args)
	// ---- agent / processes ----
	case "agentStatus":
		return b.agentStatus(args)
	case "agentInstall":
		return b.agentInstall(args)
	case "agentUninstall":
		return b.agentUninstall(args)
	case "agentWatchPorts":
		return b.agentWatchPorts(args)
	case "agentUnwatchPorts":
		return b.agentUnwatchPorts(args)
	case "agentWatchStats":
		return b.agentWatchStats(args)
	case "agentUnwatchStats":
		return b.agentUnwatchStats(args)
	case "agentFsHold":
		return b.agentFsHold(args)
	case "agentFsRelease":
		return b.agentFsRelease(args)
	case "agentWatchFs", "agentUpdateFsWatch":
		return b.agentWatchFs(args)
	case "agentUnwatchFs":
		return b.agentUnwatchFs(args)
	case "agentCall":
		return b.agentCall(args)
	case "procList":
		return b.procList(args)
	case "procKill":
		return b.procKill(args)
	// ---- search ----
	case "searchStart":
		return b.searchStart(args)
	case "searchCancel":
		return b.searchCancel(args)
	case "composeRun":
		return b.composeRun(args)
	case "composeCancel":
		return b.composeCancel(args)
	case "debugLog":
		msg, _ := argString(args, 0)
		b.mu.Lock()
		if len(b.logs) < 50 {
			b.logs = append(b.logs, msg)
		}
		b.mu.Unlock()
		return "null", nil

	default:
		return "", fmt.Errorf("%s 尚未迁移到 Go 桌面端（阶段 2）", method)
	}
}

func (b *DoxBridge) getWindow() *application.WebviewWindow {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.window
}

func (b *DoxBridge) pickDirectory(title string) (string, error) {
	if b.app == nil {
		return "", errors.New("应用尚未就绪")
	}
	path, err := b.app.Dialog.OpenFileWithOptions(&application.OpenFileDialogOptions{
		Title:                title,
		CanChooseDirectories: true,
		CanChooseFiles:       false,
		CanCreateDirectories: true,
		Window:               b.getWindow(),
	}).PromptForSingleSelection()
	if err != nil {
		return "", err
	}
	if path == "" {
		return "null", nil
	}
	return jsonString(path)
}

func (b *DoxBridge) pickAndReadFiles() (string, error) {
	if b.app == nil {
		return "", errors.New("应用尚未就绪")
	}
	paths, err := b.app.Dialog.OpenFileWithOptions(&application.OpenFileDialogOptions{
		Title:                   "选择要发送的文件",
		CanChooseFiles:          true,
		CanChooseDirectories:    false,
		AllowsMultipleSelection: true,
		Window:                  b.getWindow(),
	}).PromptForMultipleSelection()
	if err != nil {
		return "", err
	}
	out := make([]map[string]any, 0, len(paths))
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil || st.IsDir() {
			continue
		}
		if st.Size() > maxZmodemFileBytes {
			return "", fmt.Errorf("文件过大（上限 256MB）: %s", filepath.Base(p))
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return "", err
		}
		out = append(out, map[string]any{
			"name": filepath.Base(p),
			"size": len(data),
			"data": map[string]string{
				"__type": "bytes",
				"data":   base64.StdEncoding.EncodeToString(data),
			},
		})
	}
	return jsonString(out)
}

func (b *DoxBridge) writeReceivedFile(args []json.RawMessage) (string, error) {
	dir, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	name, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	data, err := argBytes(args, 2)
	if err != nil {
		return "", err
	}
	if dir == "" || name == "" {
		return "", errors.New("目录或文件名为空")
	}
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || name == "/" {
		return "", errors.New("文件名无效")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	final := filepath.Join(dir, name)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	for i := 1; ; i++ {
		f, err := os.OpenFile(final, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			if _, werr := f.Write(data); werr != nil {
				_ = f.Close()
				return "", werr
			}
			if cerr := f.Close(); cerr != nil {
				return "", cerr
			}
			return jsonString(final)
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		final = filepath.Join(dir, fmt.Sprintf("%s-%d%s", stem, i, ext))
	}
}

// ---- argument helpers ----

type termSize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

func argTerm(args []json.RawMessage, i int) (termSize, error) {
	var t termSize
	raw, err := argRequired(args, i)
	if err != nil {
		return t, err
	}
	if err := json.Unmarshal(raw, &t); err != nil {
		return t, fmt.Errorf("终端尺寸参数无效: %w", err)
	}
	if t.Cols <= 0 || t.Rows <= 0 {
		return t, fmt.Errorf("终端尺寸无效: %dx%d", t.Cols, t.Rows)
	}
	return t, nil
}

func argRequired(args []json.RawMessage, i int) (json.RawMessage, error) {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return nil, fmt.Errorf("缺少第 %d 个参数", i+1)
	}
	return args[i], nil
}

func argString(args []json.RawMessage, i int) (string, error) {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return "", nil
	}
	var s string
	if err := json.Unmarshal(args[i], &s); err != nil {
		return "", fmt.Errorf("第 %d 个参数应为字符串", i+1)
	}
	return s, nil
}

func argInt(args []json.RawMessage, i int) (int, error) {
	raw, err := argRequired(args, i)
	if err != nil {
		return 0, err
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		return 0, fmt.Errorf("第 %d 个参数应为整数", i+1)
	}
	return n, nil
}

func argBool(args []json.RawMessage, i int) bool {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return false
	}
	var v bool
	if err := json.Unmarshal(args[i], &v); err != nil {
		return false
	}
	return v
}

// bytesEnvelope is the JSON marker the renderer bridge uses for binary payloads.
type bytesEnvelope struct {
	Type string `json:"__type"`
	Data string `json:"data"`
}

// argBytes accepts either a JSON string (utf8 text) or {"__type":"bytes","data":base64}.
func argBytes(args []json.RawMessage, i int) ([]byte, error) {
	raw, err := argRequired(args, i)
	if err != nil {
		return nil, err
	}
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		return []byte(s), nil
	}
	var env bytesEnvelope
	if err := json.Unmarshal(raw, &env); err != nil || env.Type != "bytes" {
		return nil, fmt.Errorf("第 %d 个参数应为字符串或字节对象", i+1)
	}
	data, err := base64.StdEncoding.DecodeString(env.Data)
	if err != nil {
		return nil, fmt.Errorf("字节参数 base64 无效: %w", err)
	}
	return data, nil
}

func jsonString(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func compactJSON(raw json.RawMessage) (json.RawMessage, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return nil, fmt.Errorf("JSON 无效: %w", err)
	}
	return buf.Bytes(), nil
}

// helper for tests / future use
var _ = runtime.GOOS
