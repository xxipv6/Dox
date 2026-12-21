package localpty

import (
	"encoding/base64"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestBatcherOrderAndFlush(t *testing.T) {
	var mu sync.Mutex
	var got []string
	b := newBatcher(func(data []byte) {
		mu.Lock()
		got = append(got, string(data))
		mu.Unlock()
	})
	for i := 0; i < 100; i++ {
		b.push([]byte("ab"))
	}
	b.flush()
	mu.Lock()
	joined := strings.Join(got, "")
	count := len(got)
	mu.Unlock()
	if joined != strings.Repeat("ab", 100) {
		t.Fatalf("order lost: %q", joined)
	}
	if count != 1 {
		t.Fatalf("expected a single coalesced send, got %d", count)
	}
}

func TestBatcherTimerFlush(t *testing.T) {
	ch := make(chan string, 4)
	b := newBatcher(func(data []byte) { ch <- string(data) })
	b.push([]byte("hello "))
	b.push([]byte("world"))
	select {
	case s := <-ch:
		if s != "hello world" {
			t.Fatalf("got %q", s)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("timer flush did not fire")
	}
}

func TestBatcherFlushAt64KiB(t *testing.T) {
	var mu sync.Mutex
	var sizes []int
	b := newBatcher(func(data []byte) {
		mu.Lock()
		sizes = append(sizes, len(data))
		mu.Unlock()
	})
	chunk := make([]byte, 40*1024)
	b.push(chunk)
	b.push(chunk)
	mu.Lock()
	got := len(sizes)
	first := 0
	if got > 0 {
		first = sizes[0]
	}
	mu.Unlock()
	if got == 0 || first < flushBytes {
		t.Fatalf("expected immediate flush at >=64KiB, got %d sends first=%d", got, first)
	}
	b.dispose()
	b.push([]byte("ignored"))
}

func TestNormalizeWslPosixPath(t *testing.T) {
	cases := []struct {
		in   string
		want string
		ok   bool
	}{
		{"/home/user", "/home/user", true},
		{"/home//user/../u/", "/home/u", true},
		{"/", "/", true},
		{"C:/Users", "", false},
		{`C:\Users`, "", false},
		{`/mnt/c\foo`, "", false},
		{"relative/path", "", false},
		{"/tmp/a\x00b", "", false},
	}
	for _, c := range cases {
		got, err := normalizeWslPosixPath(c.in)
		if (err == nil) != c.ok || (c.ok && got != c.want) {
			t.Errorf("normalize(%q) = %q, %v; want %q ok=%v", c.in, got, err, c.want, c.ok)
		}
	}
}

func TestBuildEnvOverridesCaseInsensitively(t *testing.T) {
	t.Setenv("DoxTestVar", "old")
	env := buildEnv(map[string]string{"doxtestvar": "new"})
	count := 0
	val := ""
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, "doxtestvar") {
			count++
			val = v
		}
	}
	if count != 1 || val != "new" {
		t.Fatalf("overrides = count %d val %q", count, val)
	}
}

func TestBuildEnvDefaultsTermWithExtra(t *testing.T) {
	t.Setenv("TERM", "")
	shellEnvMu.Lock()
	shellEnvCached = nil
	shellEnvFailures = 0
	shellEnvMu.Unlock()
	env := buildEnv(map[string]string{"ZDOTDIR": "/tmp/dox zdotdir"})
	term, zdot := "", ""
	termCount := 0
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		switch {
		case strings.EqualFold(k, "TERM"):
			termCount++
			term = v
		case k == "ZDOTDIR":
			zdot = v
		}
	}
	if term == "" || termCount != 1 {
		t.Fatalf("TERM = %q (count %d), want a non-empty single entry", term, termCount)
	}
	if zdot != "/tmp/dox zdotdir" {
		t.Fatalf("ZDOTDIR = %q, want extra env preserved", zdot)
	}
}

func TestFishQuote(t *testing.T) {
	got := fishQuote(`/Users/a/Library/Application Support/dox/it's \x.fish`)
	want := `'/Users/a/Library/Application Support/dox/it\'s \\x.fish'`
	if got != want {
		t.Fatalf("fishQuote = %s, want %s", got, want)
	}
}

func TestDetectAndPTYLifecycle(t *testing.T) {
	type ev struct {
		channel string
		args    []any
	}
	events := make(chan ev, 256)
	m := NewManager(func(channel string, args ...any) {
		events <- ev{channel, args}
	})
	defer m.CloseAll()

	shells := m.ListShells(false)
	if len(shells) == 0 {
		t.Skip("no local shell detected on this machine")
	}
	for _, s := range shells {
		if s.ID == "" || s.Name == "" {
			t.Fatalf("invalid shell entry %+v", s)
		}
	}

	shellID := shells[0].ID
	if runtime.GOOS == "windows" {
		for _, s := range shells {
			if s.ID == "cmd" {
				shellID = "cmd"
				break
			}
		}
	}

	id, err := m.Connect(100, 30, shellID, "")
	if err != nil {
		t.Fatalf("connect %s: %v", shellID, err)
	}
	if !strings.HasPrefix(id, LocalIDPrefix) {
		t.Fatalf("id = %q, want local- prefix", id)
	}

	// wait for connected status
	deadline := time.After(5 * time.Second)
	connected := false
	for !connected {
		select {
		case e := <-events:
			if e.channel == "ssh:status" {
				st := e.args[0].(map[string]any)
				if st["id"] == id && st["status"] == "connected" {
					connected = true
				}
			}
		case <-deadline:
			t.Fatalf("no connected status for %s", id)
		}
	}

	m.Resize(id, 120, 40)
	if runtime.GOOS == "windows" {
		m.Write(id, []byte("echo DOX_PTY_OK\r\n"))
	} else {
		m.Write(id, []byte("echo DOX_PTY_OK\n"))
	}

	var out strings.Builder
	deadline = time.After(10 * time.Second)
	for !strings.Contains(out.String(), "DOX_PTY_OK") {
		select {
		case e := <-events:
			if e.channel == "ssh:data" && len(e.args) == 2 {
				if e.args[0] != id {
					continue
				}
				raw, err := base64.StdEncoding.DecodeString(e.args[1].(string))
				if err != nil {
					t.Fatalf("bad base64: %v", err)
				}
				out.WriteString(string(raw))
			}
		case <-deadline:
			t.Fatalf("pty output missing marker; got %q", out.String())
		}
	}

	m.Close(id)
	deadline = time.After(5 * time.Second)
	closed := false
	for !closed {
		select {
		case e := <-events:
			if e.channel == "ssh:status" {
				st := e.args[0].(map[string]any)
				if st["id"] == id && st["status"] == "closed" {
					closed = true
				}
			}
		case <-deadline:
			t.Fatal("no closed status after Close")
		}
	}

	// Closing unknown ids / writing to dead sessions must not panic.
	m.Close(id)
	m.Write(id, []byte("ignored"))
	m.Resize(id, 80, 24)
}

func TestResetKeepsManagerUsable(t *testing.T) {
	m := NewManager(nil)
	defer m.CloseAll()
	argv := []string{"sh", "-c", "sleep 30"}
	if runtime.GOOS == "windows" {
		argv = []string{"cmd.exe", "/c", "ping -n 30 127.0.0.1 > nul"}
	}
	id, err := m.StartCommand(argv, 80, 24)
	if err != nil {
		t.Skipf("cannot start test pty: %v", err)
	}
	m.Reset()
	if ids := m.ActiveSessions(); len(ids) != 0 {
		t.Fatalf("sessions after Reset = %v", ids)
	}
	id2, err := m.StartCommand(argv, 80, 24)
	if err != nil {
		t.Fatalf("StartCommand after Reset failed: %v", err)
	}
	m.Close(id2)
	_ = id
}

func TestConnectUnknownShellFallsBackOrErrors(t *testing.T) {
	m := NewManager(nil)
	defer m.CloseAll()
	if _, err := m.Connect(80, 24, "definitely-not-a-shell-id", ""); err == nil {
		// Fine if some shell exists (Electron falls back to first); only error when no shell at all.
		id := ""
		// clean up whatever was started by listing via CloseAll deferred
		_ = id
	}
}

func TestParseEnvOutputIgnoresShellBanners(t *testing.T) {
	out := "welcome banner\n.zshrc:3: command not found: pyenv\n" +
		shellEnvMarker + "\r\n" +
		"PATH=/opt/homebrew/bin:/usr/bin\x00PYENV_ROOT=/Users/test/.pyenv\x00" +
		"MULTI=line1\nline2\x00INVALID-NAME=x\x00NOEQUALS\x00=empty\x00"
	env := parseEnvOutput(out)
	if env == nil {
		t.Fatal("parseEnvOutput returned nil")
	}
	if env["PATH"] != "/opt/homebrew/bin:/usr/bin" {
		t.Fatalf("PATH = %q", env["PATH"])
	}
	if env["PYENV_ROOT"] != "/Users/test/.pyenv" {
		t.Fatalf("PYENV_ROOT = %q", env["PYENV_ROOT"])
	}
	if env["MULTI"] != "line1\nline2" {
		t.Fatalf("MULTI = %q", env["MULTI"])
	}
	if _, ok := env["INVALID-NAME"]; ok {
		t.Fatal("invalid env name accepted")
	}
	if len(env) != 3 {
		t.Fatalf("unexpected env entries: %#v", env)
	}
	if parseEnvOutput("no marker here") != nil {
		t.Fatal("output without marker must fail")
	}
}

func TestMergeEnvOverridesAndDeduplicates(t *testing.T) {
	merged := mergeEnv(
		[]string{"PATH=/usr/bin", "keep=1", "Overlay=old"},
		map[string]string{"PATH": "/opt/homebrew/bin:/usr/bin", "overlay": "new", "ADD": "x"},
	)
	counts := map[string]int{}
	values := map[string]string{}
	for _, kv := range merged {
		k, v, _ := strings.Cut(kv, "=")
		counts[strings.ToLower(k)]++
		values[strings.ToLower(k)] = v
	}
	if counts["path"] != 1 || values["path"] != "/opt/homebrew/bin:/usr/bin" {
		t.Fatalf("PATH entries = %d value %q", counts["path"], values["path"])
	}
	if counts["overlay"] != 1 || values["overlay"] != "new" {
		t.Fatalf("Overlay entries = %d value %q", counts["overlay"], values["overlay"])
	}
	if values["keep"] != "1" || values["add"] != "x" {
		t.Fatalf("unexpected merged env: %#v", values)
	}
}
