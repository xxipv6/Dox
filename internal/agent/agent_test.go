package agent

import (
	"bufio"
	"encoding/json"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAgent struct {
	mu      sync.Mutex
	calls   []string
	reqR    *io.PipeReader
	reqW    *io.PipeWriter
	outR    *io.PipeReader
	outW    *io.PipeWriter
	methods map[string]any
}

func newFakeChannel(m *Manager, sessionID, container string) (*channel, *fakeAgent) {
	reqR, reqW := io.Pipe()
	outR, outW := io.Pipe()
	fa := &fakeAgent{reqR: reqR, reqW: reqW, outR: outR, outW: outW, methods: map[string]any{}}
	go func() {
		br := bufio.NewReader(reqR)
		for {
			line, err := br.ReadBytes('\n')
			if len(line) > 0 {
				var req struct {
					ID     int    `json:"id"`
					Method string `json:"method"`
				}
				if json.Unmarshal(line, &req) == nil {
					fa.mu.Lock()
					fa.calls = append(fa.calls, req.Method)
					res := fa.methods[req.Method]
					fa.mu.Unlock()
					if res == nil {
						res = map[string]any{"ok": true}
					}
					buf, _ := json.Marshal(map[string]any{"id": req.ID, "result": res})
					_, _ = outW.Write(append(buf, '\n'))
				}
			}
			if err != nil {
				_ = outW.Close()
				return
			}
		}
	}()
	ch := &channel{
		m: m, key: keyOf(sessionID, container), sessionID: sessionID, container: container,
		stdin: reqW, closeFn: func() { _ = reqW.Close(); _ = outW.Close() },
		pending: map[int]chan response{}, closedCh: make(chan struct{}),
	}
	go ch.readLoop(outR)
	return ch, fa
}

func (fa *fakeAgent) callCount(method string) int {
	fa.mu.Lock()
	defer fa.mu.Unlock()
	n := 0
	for _, c := range fa.calls {
		if c == method {
			n++
		}
	}
	return n
}

func TestEnsureChannelSingleFlight(t *testing.T) {
	m := NewManager(Options{})
	release := make(chan struct{})
	var startCount int
	var mu sync.Mutex
	ch, _ := newFakeChannel(m, "s1", "ctr1")
	m.startHook = func(sessionID, container string) (*channel, error) {
		mu.Lock()
		startCount++
		mu.Unlock()
		<-release
		return ch, nil
	}
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := m.Call("s1", "ctr1", "ping", nil)
			errs <- err
		}()
	}
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("Call error: %v", err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if startCount != 1 {
		t.Fatalf("startChannel called %d times, want 1", startCount)
	}
}

func TestStaleChannelCloseDoesNotEmitOrDropReplacement(t *testing.T) {
	var events []string
	var evMu sync.Mutex
	m := NewManager(Options{Emit: func(channel string, args ...any) {
		evMu.Lock()
		events = append(events, channel)
		evMu.Unlock()
	}})
	key := keyOf("s1", "ctr1")
	ch1, _ := newFakeChannel(m, "s1", "ctr1")
	ch2, _ := newFakeChannel(m, "s1", "ctr1")
	m.mu.Lock()
	m.channels[key] = ch2
	m.mu.Unlock()
	ch1.close()
	evMu.Lock()
	if len(events) != 0 {
		t.Fatalf("stale close emitted %v", events)
	}
	evMu.Unlock()
	m.mu.Lock()
	if m.channels[key] != ch2 {
		t.Fatalf("replacement channel was dropped")
	}
	m.mu.Unlock()
	ch2.close()
	evMu.Lock()
	if len(events) != 3 {
		t.Fatalf("owned close events=%v, want 3 agent_closed", events)
	}
	evMu.Unlock()
}

func TestWatchPortsIdempotentAndUnwatchCloses(t *testing.T) {
	m := NewManager(Options{})
	key := keyOf("s1", "ctr1")
	ch, fa := newFakeChannel(m, "s1", "ctr1")
	m.mu.Lock()
	m.channels[key] = ch
	m.mu.Unlock()
	if err := m.WatchPorts("s1", "ctr1"); err != nil {
		t.Fatal(err)
	}
	if err := m.WatchPorts("s1", "ctr1"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	own := m.portsOwn[key]
	m.mu.Unlock()
	if own != 1 {
		t.Fatalf("portsOwn=%d want 1", own)
	}
	if fa.callCount("watch_ports") != 2 {
		t.Fatalf("watch_ports calls=%d", fa.callCount("watch_ports"))
	}
	m.UnwatchPorts("s1", "ctr1")
	select {
	case <-ch.closedCh:
	default:
		t.Fatal("channel should close after last owner unwatches")
	}
	m.mu.Lock()
	if _, ok := m.channels[key]; ok {
		t.Fatal("channel still registered after unwatch")
	}
	m.mu.Unlock()
}

func TestRebuildReplaysIntentsAndInvalidateCloses(t *testing.T) {
	var events []string
	var evMu sync.Mutex
	m := NewManager(Options{Emit: func(channel string, args ...any) {
		evMu.Lock()
		events = append(events, channel)
		evMu.Unlock()
	}})
	key := keyOf("s1", "ctr1")
	m.mu.Lock()
	m.portsOwn[key] = 1
	m.fsActive[key] = true
	m.fsDirs[key] = []string{"/workspace"}
	m.mu.Unlock()
	ch, fa := newFakeChannel(m, "s1", "ctr1")
	var starts int
	m.startHook = func(sessionID, container string) (*channel, error) {
		starts++
		return ch, nil
	}
	m.Rebuild("s1")
	if starts != 1 {
		t.Fatalf("starts=%d", starts)
	}
	if fa.callCount("watch_ports") != 1 || fa.callCount("fs_watch") != 1 {
		t.Fatalf("watch replay calls=%v", fa.calls)
	}
	// intents survive invalidate; reconnect rebuilds on a fresh channel.
	m.Invalidate("s1")
	select {
	case <-ch.closedCh:
	default:
		t.Fatal("invalidate did not close channel")
	}
	evMu.Lock()
	if len(events) != 3 {
		t.Fatalf("invalidate events=%v", events)
	}
	evMu.Unlock()
	ch2, fa2 := newFakeChannel(m, "s1", "ctr1")
	m.startHook = func(sessionID, container string) (*channel, error) { return ch2, nil }
	m.Rebuild("s1")
	if fa2.callCount("watch_ports") != 1 || fa2.callCount("fs_watch") != 1 {
		t.Fatalf("rebuild after invalidate calls=%v", fa2.calls)
	}
}

func TestUninstalledBlocksReconnect(t *testing.T) {
	m := NewManager(Options{})
	key := keyOf("s1", "ctr1")
	m.mu.Lock()
	m.uninstalled[key] = true
	m.mu.Unlock()
	started := false
	m.startHook = func(sessionID, container string) (*channel, error) {
		started = true
		return nil, nil
	}
	_, err := m.Call("s1", "ctr1", "ping", nil)
	if err == nil || !strings.Contains(err.Error(), "已卸载") {
		t.Fatalf("err=%v", err)
	}
	if started {
		t.Fatal("startChannel must not run for uninstalled target")
	}
}

func TestUninstallReceiptAndHelpers(t *testing.T) {
	if !parseUninstallReceipt("noise\n{\"ok\":true}\n") {
		t.Fatal("receipt not parsed")
	}
	if parseUninstallReceipt(`{"ok":false}`) {
		t.Fatal("false receipt accepted")
	}
	err := &sshExitErrForTest{}
	if !unknownUninstall(err, "unknown subcommand: uninstall") {
		t.Fatal("unknown subcommand not detected")
	}
	if unknownUninstall(err, "permission denied") {
		t.Fatal("false positive unknown subcommand")
	}
	if !validContainerName("web-1") || validContainerName("-oops") || validContainerName("a b") {
		t.Fatal("container validation")
	}
}

type sshExitErrForTest struct{}

func (e *sshExitErrForTest) Error() string { return "exit status 2" }
