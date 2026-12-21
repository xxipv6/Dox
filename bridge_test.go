package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/xxipv6/Dox/internal/cli"
	"github.com/xxipv6/Dox/internal/localpty"
	"github.com/xxipv6/Dox/internal/secrets"
	"github.com/xxipv6/Dox/internal/store"
)

func newTestBridge(t *testing.T) *DoxBridge {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("DOX_USER_DATA_DIR", dir)
	return newBridge(store.New(dir), secrets.New(dir), time.Now(), localpty.Scripts{})
}

func mustCall(t *testing.T, b *DoxBridge, method string, args ...any) string {
	t.Helper()
	rawArgs := "[]"
	if len(args) > 0 {
		enc, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		rawArgs = string(enc)
	}
	res, err := b.Call(method, rawArgs)
	if err != nil {
		t.Fatalf("Call(%s) error: %v", method, err)
	}
	return res
}

func TestBridgeSettingsAndLayout(t *testing.T) {
	b := newTestBridge(t)
	if res := mustCall(t, b, "getSettings"); res != "null" {
		t.Fatalf("initial getSettings = %q", res)
	}
	mustCall(t, b, "setSettings", map[string]any{"uiTheme": "dark", "fontSize": 16})
	got := mustCall(t, b, "getSettings")
	var cfg map[string]any
	if err := json.Unmarshal([]byte(got), &cfg); err != nil || cfg["uiTheme"] != "dark" || cfg["fontSize"] != float64(16) {
		t.Fatalf("settings = %q err=%v", got, err)
	}
	if res := mustCall(t, b, "getLayout"); res != "null" {
		t.Fatalf("initial getLayout = %q", res)
	}
	mustCall(t, b, "setLayout", map[string]any{"tabs": []map[string]any{{
		"kind": "local", "title": "本地终端", "split": "none", "paneCount": 1, "active": true,
	}}})
	got = mustCall(t, b, "getLayout")
	var layout store.LayoutSnapshot
	if err := json.Unmarshal([]byte(got), &layout); err != nil || len(layout.Tabs) != 1 || layout.Tabs[0].Kind != "local" {
		t.Fatalf("layout = %q err=%v", got, err)
	}
}

func TestBridgeSessionsEncryptCredential(t *testing.T) {
	b := newTestBridge(t)
	if res := mustCall(t, b, "listSessions"); res != "[]" {
		t.Fatalf("initial sessions = %q", res)
	}
	saved := mustCall(t, b, "saveSession", map[string]any{
		"name": "box", "host": "h", "port": 22, "username": "u", "authType": "key",
	})
	var s store.SavedSession
	if err := json.Unmarshal([]byte(saved), &s); err != nil || s.ID == "" {
		t.Fatalf("saved = %q err=%v", saved, err)
	}
	pwSaved := mustCall(t, b, "saveSession", map[string]any{
		"name": "p", "host": "h", "port": 22, "username": "u", "authType": "password", "password": "secret",
	})
	var ps store.SavedSession
	if err := json.Unmarshal([]byte(pwSaved), &ps); err != nil || ps.ID == "" {
		t.Fatalf("saved pw = %q err=%v", pwSaved, err)
	}
	list := mustCall(t, b, "listSessions")
	if strings.Contains(list, "secret") || !strings.Contains(list, ps.ID) {
		t.Fatalf("list = %s", list)
	}
	raw, err := os.ReadFile(filepath.Join(os.Getenv("DOX_USER_DATA_DIR"), "dox-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret") {
		t.Fatalf("plaintext password leaked to disk: %s", raw)
	}
	conn, err := b.st.ResolveConnection(ps.ID)
	if err != nil || conn.Password != "secret" {
		t.Fatalf("resolved = %+v err=%v", conn, err)
	}
	mustCall(t, b, "deleteSession", ps.ID)
	mustCall(t, b, "deleteSession", s.ID)
	if res := mustCall(t, b, "listSessions"); res != "[]" {
		t.Fatalf("after delete = %q", res)
	}
}

func TestBridgeSnippets(t *testing.T) {
	b := newTestBridge(t)
	saved := mustCall(t, b, "saveSnippet", map[string]any{"name": "ls", "command": "ls -la"})
	var sn store.CommandSnippet
	if err := json.Unmarshal([]byte(saved), &sn); err != nil || sn.ID == "" {
		t.Fatal(err)
	}
	if !strings.Contains(mustCall(t, b, "listSnippets"), "ls -la") {
		t.Fatal("snippet missing")
	}
	mustCall(t, b, "deleteSnippet", sn.ID)
	if res := mustCall(t, b, "listSnippets"); res != "[]" {
		t.Fatalf("after delete = %q", res)
	}
}

func TestBridgeLocalShellsAndTerminal(t *testing.T) {
	b := newTestBridge(t)
	raw := mustCall(t, b, "listLocalShells", false)
	var shells []map[string]any
	if err := json.Unmarshal([]byte(raw), &shells); err != nil || len(shells) == 0 {
		t.Fatalf("shells = %q err=%v", raw, err)
	}
	// connectLocal + input + disconnect through the RPC surface
	idRaw := mustCall(t, b, "connectLocal", map[string]any{"cols": 100, "rows": 30}, "", "")
	var id string
	if err := json.Unmarshal([]byte(idRaw), &id); err != nil || !strings.HasPrefix(id, "local-") {
		t.Fatalf("connectLocal = %q err=%v", idRaw, err)
	}
	mustCall(t, b, "resize", id, 120, 40)
	// bytes envelope accepted as input
	b64 := base64.StdEncoding.EncodeToString([]byte("echo\r\n"))
	inputJSON := `["` + id + `",{"__type":"bytes","data":"` + b64 + `"}]`
	if _, err := b.Call("input", inputJSON); err != nil {
		t.Fatal(err)
	}
	mustCall(t, b, "disconnect", id)
	// wait until manager reports no active sessions (process exit)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if len(b.local.ActiveSessions()) == 0 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if n := len(b.local.ActiveSessions()); n != 0 {
		t.Fatalf("active sessions after disconnect = %d", n)
	}
}

func TestBridgeWriteReceivedFileAndErrors(t *testing.T) {
	b := newTestBridge(t)
	dir := t.TempDir()
	data := []byte{0, 1, 2, 'h', 'i'}
	res := mustCall(t, b, "writeReceivedFile", dir, "a.bin", map[string]string{
		"__type": "bytes", "data": base64.StdEncoding.EncodeToString(data),
	})
	var firstPath string
	if err := json.Unmarshal([]byte(res), &firstPath); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(firstPath)
	if err != nil || string(got) != string(data) {
		t.Fatalf("written = %v err=%v", got, err)
	}
	// second write with same name gets a suffix instead of overwriting
	res2 := mustCall(t, b, "writeReceivedFile", dir, "a.bin", map[string]string{
		"__type": "bytes", "data": base64.StdEncoding.EncodeToString([]byte("x")),
	})
	var secondPath string
	if err := json.Unmarshal([]byte(res2), &secondPath); err != nil {
		t.Fatal(err)
	}
	if secondPath == firstPath || filepath.Base(secondPath) != "a-1.bin" {
		t.Fatalf("second path = %q first = %q", secondPath, firstPath)
	}

	if _, err := b.Call("connect", `[]`); err == nil || strings.Contains(err.Error(), "尚未迁移") {
		t.Fatalf("connect error = %v", err)
	}
	if res := mustCall(t, b, "listTransfers"); res != "[]" {
		t.Fatalf("listTransfers = %q", res)
	}
	if res := mustCall(t, b, "updaterGetState"); !strings.Contains(res, fmt.Sprintf(`"supported":%t`, runtime.GOOS == "windows")) {
		t.Fatalf("updaterGetState = %q", res)
	}
	if _, err := b.Call("openExternal", `["javascript:alert(1)"]`); err == nil {
		t.Fatal("openExternal should reject non-http URL")
	}
	if _, err := b.Call("pickDirectory", `["x"]`); err == nil {
		t.Fatal("pickDirectory without app should error")
	}
}

func TestBridgeCliQueueAndBootArgs(t *testing.T) {
	b := newTestBridge(t)
	b.setBootArgs([]string{"dox.exe", "--cli=connect", "--target=root@h:22"})
	b.enqueueCli(cli.Command{Kind: "focus"})
	b.mu.Lock()
	if len(b.cliPending) != 1 {
		t.Fatalf("pending before ready = %d", len(b.cliPending))
	}
	b.mu.Unlock()
	mustCall(t, b, "cliCommandReady")
	mustCall(t, b, "cliCommandReady")
	b.mu.Lock()
	if !b.rendererOK || !b.bootUsed || len(b.cliPending) != 0 {
		b.mu.Unlock()
		t.Fatalf("after ready: ready=%v bootUsed=%v pending=%d", b.rendererOK, b.bootUsed, len(b.cliPending))
	}
	b.mu.Unlock()
	// second ready must not re-deliver boot args
	mustCall(t, b, "cliCommandReady")
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.callOrder) == 0 {
		t.Fatal("call tracking empty")
	}
}

func TestArgBytesRejectsBadEnvelope(t *testing.T) {
	if _, err := argBytes([]json.RawMessage{json.RawMessage(`{"__type":"nope","data":"x"}`)}, 0); err == nil {
		t.Fatal("expected error for non-bytes envelope")
	}
	got, err := argBytes([]json.RawMessage{json.RawMessage(`"hello"`)}, 0)
	if err != nil || string(got) != "hello" {
		t.Fatalf("string arg bytes = %q err=%v", got, err)
	}
}
