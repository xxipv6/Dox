package desktop

import "github.com/wailsapp/wails/v3/pkg/application"

// WindowOptions builds the main window options. Windows/Linux use a frameless
// window with renderer-drawn controls; macOS keeps the native titled frame with
// hiddenInset so AppKit draws the traffic lights while the Vue title bar fills
// the full-size content area and handles dragging via --wails-draggable.
func WindowOptions(goos string, bg application.RGBA) application.WebviewWindowOptions {
	opts := application.WebviewWindowOptions{
		Title:            "Dox",
		Width:            1440,
		Height:           900,
		MinWidth:         960,
		MinHeight:        600,
		URL:              "/",
		EnableFileDrop:   true,
		BackgroundColour: bg,
	}
	if goos == "darwin" {
		opts.Mac = application.MacWindow{TitleBar: application.MacTitleBarHiddenInset}
	} else {
		opts.Frameless = true
	}
	return opts
}
