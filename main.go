package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/wailsapp/wails/v3/pkg/events"

	"github.com/xxipv6/Dox/internal/desktop"
	"github.com/xxipv6/Dox/internal/localpty"
	"github.com/xxipv6/Dox/internal/secrets"
	"github.com/xxipv6/Dox/internal/store"
)

//go:embed all:web/dist
var webAssets embed.FS

//go:embed internal/localpty/scripts/dox-profile.ps1 internal/localpty/scripts/dox-bashrc.sh internal/localpty/scripts/dox-zshrc.zsh internal/localpty/scripts/dox-fish.fish
var integrationScripts embed.FS

//go:embed build/icon.png
var appIcon []byte

// The bundled dox-agent binaries are embedded into the desktop binary so
// opt-in "remote assistant" installation works without external resources.
//
//go:embed build/agent/dox-agent-linux-amd64
var agentLinuxAMD64 []byte

//go:embed build/agent/dox-agent-linux-arm64
var agentLinuxARM64 []byte

//go:embed build/agent/version.txt
var bundledAgentVersionRaw string

// DoxBridge is the single Wails-bound service exposed to the renderer.
// It delegates to internal/desktop so package main stays a thin platform shell.
type DoxBridge struct {
	inner *desktop.DoxBridge
}

// Call is the only exported method: Call(method, argsJSON) -> resultJSON.
func (b *DoxBridge) Call(method string, argsJSON string) (string, error) {
	return b.inner.Call(method, argsJSON)
}

func (b *DoxBridge) attachApp(app *application.App)                 { b.inner.AttachApp(app) }
func (b *DoxBridge) attachWindow(window *application.WebviewWindow) { b.inner.AttachWindow(window) }
func (b *DoxBridge) markRuntimeReady()                              { b.inner.MarkRuntimeReady() }
func (b *DoxBridge) emit(channel string, args ...any)               { b.inner.Emit(channel, args...) }
func (b *DoxBridge) handleSecondInstance(data application.SecondInstanceData) {
	b.inner.HandleSecondInstance(data)
}
func (b *DoxBridge) setBootArgs(args []string) { b.inner.SetBootArgs(args) }
func (b *DoxBridge) shutdown()                 { b.inner.Shutdown() }

// writeIntegrationScripts materialises shell integration scripts into userData,
// mirroring Electron's ensureScripts() layout so zsh ZDOTDIR passthrough works.
func writeIntegrationScripts(dataDir string) localpty.Scripts {
	dir := filepath.Join(dataDir, "shell-integration")
	zdotdir := filepath.Join(dir, "zdotdir")
	if err := os.MkdirAll(zdotdir, 0o700); err != nil {
		return localpty.Scripts{}
	}
	write := func(embedPath, target string) bool {
		b, err := integrationScripts.ReadFile(embedPath)
		if err != nil {
			return false
		}
		return os.WriteFile(target, b, 0o600) == nil
	}
	ps1 := filepath.Join(dir, "dox-profile.ps1")
	sh := filepath.Join(dir, "dox-bashrc.sh")
	fish := filepath.Join(dir, "dox.fish")
	okPS := write("internal/localpty/scripts/dox-profile.ps1", ps1)
	okSh := write("internal/localpty/scripts/dox-bashrc.sh", sh)
	okZsh := write("internal/localpty/scripts/dox-zshrc.zsh", filepath.Join(zdotdir, ".zshrc"))
	okFish := write("internal/localpty/scripts/dox-fish.fish", fish)
	passthrough := func(name string) string {
		return "# Dox：ZDOTDIR 被占用后 zsh 不再自动读 ~/" + name + "，在这里补回\nif [ -f \"$HOME/" + name + "\" ]; then\n  . \"$HOME/" + name + "\"\nfi\n"
	}
	_ = os.WriteFile(filepath.Join(zdotdir, ".zshenv"), []byte(passthrough(".zshenv")), 0o600)
	_ = os.WriteFile(filepath.Join(zdotdir, ".zprofile"), []byte(passthrough(".zprofile")), 0o600)
	if !okPS || !okSh || !okZsh || !okFish {
		return localpty.Scripts{}
	}
	return localpty.Scripts{PS1: ps1, Sh: sh, Zdotdir: zdotdir, Fish: fish}
}

// nativeConfigMiddleware serves the synchronous platform config consumed by the
// renderer bridge (window.api.platform / windowsBuildNumber) before Vue starts.
func nativeConfigMiddleware(cfg map[string]any) application.Middleware {
	payload, _ := json.Marshal(cfg)
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/native-config.json" {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.Header().Set("Cache-Control", "no-store")
				_, _ = w.Write(payload)
				return
			}
			if r.URL.Path == "/favicon.ico" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

// backgroundColor mirrors src/main/theme.ts BACKGROUND; only a sane initial paint,
// the renderer applies the real theme as soon as CSS loads.
func backgroundColor(dataDir string) application.RGBA {
	raw, err := store.New(dataDir).GetSettings()
	if err == nil && raw != nil {
		var s struct {
			UITheme string `json:"uiTheme"`
		}
		if json.Unmarshal(raw, &s) == nil && (s.UITheme == "dark" || (s.UITheme == "system" && desktop.SystemPrefersDark())) {
			return application.NewRGB(11, 18, 32)
		}
	}
	return application.NewRGB(248, 250, 255)
}

func main() {
	if handled, code := desktop.HandleUpdaterHelper(os.Args); handled {
		os.Exit(code)
	}
	startedAt := time.Now()
	dataDir := store.UserDataDir()
	st := store.New(dataDir)
	webviewPath := filepath.Join(dataDir, "wails-webview")
	if err := os.MkdirAll(webviewPath, 0o700); err != nil {
		fmt.Fprintln(os.Stderr, "create webview dir:", err)
		os.Exit(1)
	}

	dist, err := fs.Sub(webAssets, "web/dist")
	if err != nil {
		fmt.Fprintln(os.Stderr, "assets:", err)
		os.Exit(1)
	}

	bridge := &DoxBridge{inner: desktop.NewBridge(
		st,
		secrets.New(dataDir),
		startedAt,
		writeIntegrationScripts(dataDir),
		desktop.AgentAssets{AMD64: agentLinuxAMD64, ARM64: agentLinuxARM64, Version: bundledAgentVersionRaw},
	)}
	nativeCfg := map[string]any{"platform": desktop.PlatformName()}
	if build := desktop.WindowsBuildNumber(); build != nil {
		nativeCfg["windowsBuildNumber"] = *build
	}

	windowsOpts := application.WindowsOptions{
		WebviewUserDataPath: webviewPath,
	}
	// Optional WebView2 remote debugging (off by default) for automated verification.
	if port := os.Getenv("DOX_DEBUG_CDP_PORT"); port != "" {
		windowsOpts.AdditionalBrowserArgs = []string{"--remote-debugging-port=" + port}
	}

	app := application.New(application.Options{
		Name:        "Dox",
		Description: "Dox - 跨平台 SSH 终端与 SFTP 文件管理器",
		Icon:        appIcon,
		Services: []application.Service{
			application.NewService(bridge),
		},
		Assets: application.AssetOptions{
			Handler:        application.AssetFileServerFS(dist),
			Middleware:     nativeConfigMiddleware(nativeCfg),
			DisableLogging: true,
		},
		Windows: windowsOpts,
		SingleInstance: &application.SingleInstanceOptions{
			UniqueID: "com.dox.terminal",
			OnSecondInstanceLaunch: func(data application.SecondInstanceData) {
				bridge.handleSecondInstance(data)
			},
		},
		OnShutdown: func() {
			bridge.shutdown()
		},
	})
	bridge.attachApp(app)

	win := app.Window.NewWithOptions(desktop.WindowOptions(runtime.GOOS, backgroundColor(dataDir)))
	bridge.attachWindow(win)

	// macOS：点红绿灯关闭只隐藏窗口，不销毁。Wails 默认会把窗口从 WindowManager
	// 移除，之后点 Dock 图标触发 applicationShouldHandleReopen 时找不到可显示的
	// 窗口，表现为「点了图标打不开」。隐藏还能保留终端/SSH 会话。
	if runtime.GOOS == "darwin" {
		win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent) {
			e.Cancel()
			win.Hide()
		})
		app.Event.OnApplicationEvent(events.Mac.ApplicationShouldHandleReopen, func(e *application.ApplicationEvent) {
			win.Restore()
			win.Show()
			win.Focus()
		})

		// macOS 应用菜单沿用 Electron 版的约定：⌘W 关标签（菜单加速键优先于
		// 网页，渲染层收不到 keydown），⌘⇧W 关窗口；不挂 Wails 默认菜单，
		// 否则会多出 Help → Learn More（把主窗口导航到 wails.io）和 Reload。
		menu := app.Menu.New()
		menu.AddRole(application.AppMenu)
		fileMenu := menu.AddSubmenu("文件")
		fileMenu.Add("关闭标签").
			SetAccelerator("CmdOrCtrl+W").
			OnClick(func(*application.Context) {
				bridge.emit("menu:closeTab")
			})
		fileMenu.Add("关闭窗口").
			SetAccelerator("CmdOrCtrl+Shift+W").
			OnClick(func(*application.Context) {
				win.Close()
			})
		menu.AddRole(application.EditMenu)
		menu.AddRole(application.WindowMenu)
		app.Menu.Set(menu)
	}

	win.OnWindowEvent(events.Common.WindowRuntimeReady, func(e *application.WindowEvent) {
		bridge.markRuntimeReady()
	})
	win.OnWindowEvent(events.Common.WindowMaximise, func(e *application.WindowEvent) {
		bridge.emit("window:state", map[string]any{"maximized": true})
	})
	win.OnWindowEvent(events.Common.WindowUnMaximise, func(e *application.WindowEvent) {
		bridge.emit("window:state", map[string]any{"maximized": false})
	})
	win.OnWindowEvent(events.Common.WindowFilesDropped, func(e *application.WindowEvent) {
		files := e.Context().DroppedFiles()
		if files == nil {
			files = []string{}
		}
		payload := map[string]any{"files": files}
		if d := e.Context().DropTargetDetails(); d != nil {
			payload["target"] = map[string]any{
				"x":          d.X,
				"y":          d.Y,
				"id":         d.ElementID,
				"classList":  d.ClassList,
				"attributes": d.Attributes,
			}
		}
		bridge.emit("files-dropped", payload)
	})

	bridge.setBootArgs(os.Args[1:])

	if err := app.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "application.Run:", err)
		os.Exit(1)
	}
}
