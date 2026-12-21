package desktop

import (
	"testing"

	"github.com/wailsapp/wails/v3/pkg/application"
)

func TestWindowOptionsKeepsNativeTitleBarOnMacOS(t *testing.T) {
	bg := application.NewRGB(11, 18, 32)
	mac := WindowOptions("darwin", bg)
	if mac.Frameless {
		t.Fatal("darwin window must keep the native frame so traffic lights stay visible")
	}
	if mac.Mac.TitleBar != application.MacTitleBarHiddenInset {
		t.Fatalf("darwin title bar = %+v, want MacTitleBarHiddenInset", mac.Mac.TitleBar)
	}
	if mac.Mac.InvisibleTitleBarHeight != 0 {
		t.Fatalf("darwin invisible title bar = %d, native drag strip would intercept titlebar controls", mac.Mac.InvisibleTitleBarHeight)
	}
	if mac.BackgroundColour != bg {
		t.Fatalf("background colour not preserved: %+v", mac.BackgroundColour)
	}
}

func TestWindowOptionsUsesCustomControlsElsewhere(t *testing.T) {
	bg := application.NewRGB(248, 250, 255)
	for _, goos := range []string{"windows", "linux"} {
		opts := WindowOptions(goos, bg)
		if !opts.Frameless {
			t.Fatalf("%s window must stay frameless", goos)
		}
		if opts.Mac.TitleBar != (application.MacTitleBar{}) {
			t.Fatalf("%s should not configure mac title bar: %+v", goos, opts.Mac)
		}
	}
}
