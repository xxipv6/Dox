package cli

import (
	"runtime"
	"testing"
)

func TestParseArgv(t *testing.T) {
	if runtime.GOOS == "windows" {
		got := ParseArgv([]string{"dox.exe", "--cli=local", `--cwd=C:\work\dir"`})
		if got == nil || got.Kind != "local" || got.Cwd != `C:\work\dir` {
			t.Fatalf("windows trailing quote not stripped: %+v", got)
		}
	}
	tests := []struct {
		name string
		argv []string
		want *Command
	}{
		{"empty", []string{"dox.exe"}, nil},
		{"focus equals", []string{"dox.exe", "--cli=focus"}, &Command{Kind: "focus"}},
		{"focus bare", []string{"dox.exe", "--cli", "focus"}, &Command{Kind: "focus"}},
		{"local with cwd", []string{"dox.exe", "--cli=local", `--cwd=C:\work\dir`}, &Command{Kind: "local", Cwd: `C:\work\dir`}},
		{"local missing cwd", []string{"dox.exe", "--cli=local"}, nil},
		{"local empty cwd", []string{"dox.exe", "--cli=local", "--cwd="}, nil},
		{"connect", []string{"dox.exe", "--cli=connect", "--target=root@1.2.3.4:2222"}, &Command{Kind: "connect", Target: "root@1.2.3.4:2222"}},
		{"connect missing target", []string{"dox.exe", "--cli=connect"}, nil},
		{"unknown action", []string{"dox.exe", "--cli=nope"}, nil},
		{"first cli flag wins", []string{"dox.exe", "--cli=focus", "--cli=connect", "--target=a@b"}, &Command{Kind: "focus"}},
		{"cwd order independent", []string{"dox.exe", "--cwd=/tmp/x", "--cli=local"}, &Command{Kind: "local", Cwd: "/tmp/x"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseArgv(tt.argv)
			if tt.want == nil {
				if got != nil {
					t.Fatalf("got %+v, want nil", got)
				}
				return
			}
			if got == nil || *got != *tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
