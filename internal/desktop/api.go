package desktop

import (
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// AttachApp wires the Wails application instance after application.New.
func (b *DoxBridge) AttachApp(app *application.App) {
	b.app = app
}

// AttachWindow registers the main window used for focus and dialogs.
func (b *DoxBridge) AttachWindow(window *application.WebviewWindow) {
	b.mu.Lock()
	b.window = window
	b.mu.Unlock()
}

// MarkRuntimeReady records the WebView runtime-ready timestamp used by smoke reports.
func (b *DoxBridge) MarkRuntimeReady() {
	b.mu.Lock()
	b.runtimeAt = time.Now()
	b.mu.Unlock()
}

// Emit sends a renderer event on the "dox:event" envelope.
func (b *DoxBridge) Emit(channel string, args ...any) {
	b.emit(channel, args...)
}

// HandleSecondInstance processes CLI arguments forwarded by another Dox instance.
func (b *DoxBridge) HandleSecondInstance(data application.SecondInstanceData) {
	b.handleSecondInstance(data)
}

// SetBootArgs stores command-line arguments from initial launch.
func (b *DoxBridge) SetBootArgs(args []string) {
	b.setBootArgs(args)
}

// Shutdown closes terminals, SSH sessions, transfer queues, and background services.
func (b *DoxBridge) Shutdown() {
	b.shutdown()
}
