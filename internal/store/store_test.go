package store

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettingsRoundTripPreservesOtherKeys(t *testing.T) {
	dir := t.TempDir()
	// simulate an existing electron-store file with legacy key + other fields
	legacy := `{
	"settings": {"themeId":"auto","uiTheme":"dark"},
	"lastSeenVersion": "0.1.10"
}`
	if err := os.WriteFile(filepath.Join(dir, "dox-settings.json"), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	st := New(dir)
	got, err := st.GetSettings()
	if err != nil || !strings.Contains(string(got), `"uiTheme":"dark"`) {
		t.Fatalf("GetSettings = %q err=%v", got, err)
	}
	if err := st.SetSettings(json.RawMessage(`{"themeId":"auto","uiTheme":"light","fontSize":16}`)); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(st.Path("dox-settings.json"))
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	if string(doc["lastSeenVersion"]) != `"0.1.10"` {
		t.Fatalf("legacy key lost: %s", doc["lastSeenVersion"])
	}
	var cfg map[string]any
	if err := json.Unmarshal(doc["settings"], &cfg); err != nil || cfg["fontSize"] != float64(16) {
		t.Fatalf("settings not updated: %s", doc["settings"])
	}

	// missing file -> nil
	st2 := New(t.TempDir())
	if got, err := st2.GetSettings(); err != nil || got != nil {
		t.Fatalf("missing settings = %v err=%v", got, err)
	}
	// invalid json rejected
	if err := st.SetSettings(json.RawMessage(`{bad`)); err == nil {
		t.Fatal("expected invalid settings json error")
	}
}

func TestLayoutValidation(t *testing.T) {
	st := New(t.TempDir())
	if got, err := st.GetLayout(); err != nil || got != nil {
		t.Fatalf("initial layout = %v err=%v", got, err)
	}
	good := json.RawMessage(`{"tabs":[{"kind":"local","title":"本地终端","split":"none","paneCount":1,"active":true,"cwd":"D:\\work"}]}`)
	if err := st.SetLayout(good); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetLayout()
	if err != nil {
		t.Fatal(err)
	}
	var snap LayoutSnapshot
	if err := json.Unmarshal(got, &snap); err != nil || len(snap.Tabs) != 1 || snap.Tabs[0].Kind != "local" || snap.Tabs[0].Cwd != `D:\work` {
		t.Fatalf("layout = %q err=%v", got, err)
	}
	if err := st.SetLayout(json.RawMessage(`{"tabs":"nope"}`)); err == nil {
		t.Fatal("expected error for non-array tabs")
	}
	// corrupt file on disk -> GetLayout returns nil, no startup failure
	if err := os.WriteFile(st.Path("dox-layout.json"), []byte(`{"layout":{"tabs":"nope"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetLayout(); err != nil || got != nil {
		t.Fatalf("malformed layout = %v err=%v, want nil/nil", got, err)
	}
}

func TestSessionsCompatibilityAndNoPlaintextCredentials(t *testing.T) {
	dir := t.TempDir()
	st := New(dir)
	seed := `{
	"sessions": [
		{
			"id": "s1",
			"name": "AI-external",
			"host": "home.xipv6.com",
			"port": 22,
			"username": "root",
			"authType": "password",
			"encryptedPassword": "enc:djEw3QPzte74"
		}
	],
	"snippets": [],
	"aiAccounts": [{"id":"a1","name":"DeepSeek","provider":"deepseek","encryptedKey":"enc:abc"}]
}`
	if err := os.WriteFile(filepath.Join(dir, "dox-config.json"), []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	list, err := st.ListSessions()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].ID != "s1" || list[0].Host != "home.xipv6.com" {
		t.Fatalf("list = %+v", list)
	}
	raw, _ := json.Marshal(list[0])
	if strings.Contains(string(raw), "enc:") || strings.Contains(string(raw), "encrypted") {
		t.Fatalf("public summary leaks secret fields: %s", raw)
	}

	// edit without password preserves old ciphertext and id
	saved, err := st.SaveSession(SaveSessionInput{ID: "s1", Name: "AI-ext-renamed", Host: "home.xipv6.com", Port: 2222, Username: "root", AuthType: "password"})
	if err != nil {
		t.Fatal(err)
	}
	if saved.ID != "s1" || saved.Name != "AI-ext-renamed" || saved.Port != 2222 {
		t.Fatalf("saved = %+v", saved)
	}
	b, _ := os.ReadFile(st.Path("dox-config.json"))
	if !strings.Contains(string(b), `"encryptedPassword": "enc:djEw3QPzte74"`) {
		t.Fatalf("old ciphertext lost: %s", b)
	}
	if !strings.Contains(string(b), `"enc:abc"`) {
		t.Fatalf("ai account ciphertext lost: %s", b)
	}

	// new session gets generated id and default name
	newS, err := st.SaveSession(SaveSessionInput{Host: "h", Port: 22, Username: "u", AuthType: "key", PrivateKeyPath: "/k"})
	if err != nil {
		t.Fatal(err)
	}
	if newS.ID == "" || newS.Name != "u@h" {
		t.Fatalf("new saved = %+v", newS)
	}
	// self jump guard
	self, err := st.SaveSession(SaveSessionInput{ID: newS.ID, Name: "x", Host: "h", Port: 22, Username: "u", AuthType: "key", JumpHostID: newS.ID})
	if err != nil {
		t.Fatal(err)
	}
	if self.JumpHostID != "" {
		t.Fatalf("self jump not stripped: %+v", self)
	}

	// plaintext password must be refused without touching the file
	before, _ := os.ReadFile(st.Path("dox-config.json"))
	_, err = st.SaveSession(SaveSessionInput{Host: "h", Port: 22, Username: "u", AuthType: "password", Password: "secret"})
	if !errors.Is(err, ErrCredentialsNotMigrated) {
		t.Fatalf("err = %v, want ErrCredentialsNotMigrated", err)
	}
	after, _ := os.ReadFile(st.Path("dox-config.json"))
	if string(before) != string(after) {
		t.Fatal("file changed after refused credential save")
	}
	if strings.Contains(string(after), "secret") {
		t.Fatal("plaintext secret reached disk")
	}

	// delete
	if err := st.DeleteSession("s1"); err != nil {
		t.Fatal(err)
	}
	list, _ = st.ListSessions()
	if len(list) != 1 || list[0].ID != newS.ID {
		t.Fatalf("after delete = %+v", list)
	}

	// AI accounts strip encryptedKey
	accs, err := st.ListAIAccounts()
	if err != nil || len(accs) != 1 || accs[0].ID != "a1" || accs[0].Provider != "deepseek" {
		t.Fatalf("ai accounts = %+v err=%v", accs, err)
	}
	rawAccs, _ := json.Marshal(accs)
	if strings.Contains(string(rawAccs), "enc:") || strings.Contains(string(rawAccs), "encrypted") {
		t.Fatalf("ai summary leaks key: %s", rawAccs)
	}
}

type fakeCipher struct{}

func (fakeCipher) Encrypt(plain string) (string, error) {
	return "enc:FAKE:" + plain, nil
}
func (fakeCipher) Decrypt(stored string) (string, error) {
	return strings.TrimPrefix(stored, "enc:FAKE:"), nil
}

func TestSaveSessionWithCipherAndResolveConnection(t *testing.T) {
	st := New(t.TempDir())
	st.SetCipher(fakeCipher{})
	saved, err := st.SaveSession(SaveSessionInput{
		Name: "box", Host: "h", Port: 22, Username: "u", AuthType: "password", Password: "pw",
	})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(st.Path("dox-config.json"))
	if !strings.Contains(string(b), `"encryptedPassword": "enc:FAKE:pw"`) {
		t.Fatalf("ciphertext not stored: %s", b)
	}
	// editing without password preserves ciphertext and resolves the old password
	_, err = st.SaveSession(SaveSessionInput{ID: saved.ID, Name: "box2", Host: "h", Port: 2222, Username: "u", AuthType: "password"})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := st.ResolveConnection(saved.ID)
	if err != nil || conn.Password != "pw" || conn.Port != 2222 {
		t.Fatalf("resolve = %+v err=%v", conn, err)
	}
	// updating password re-encrypts
	_, err = st.SaveSession(SaveSessionInput{ID: saved.ID, Name: "box2", Host: "h", Port: 22, Username: "u", AuthType: "password", Password: "pw2"})
	if err != nil {
		t.Fatal(err)
	}
	conn, _ = st.ResolveConnection(saved.ID)
	if conn.Password != "pw2" {
		t.Fatalf("password not updated: %+v", conn)
	}
	if _, err := st.ResolveConnection("missing"); err == nil {
		t.Fatal("expected missing session error")
	}
}

func TestSaveAIAccountWithCipher(t *testing.T) {
	st := New(t.TempDir())
	if _, err := st.SaveAIAccount(SaveAIAccountInput{Name: "a", Provider: "deepseek", APIKey: "k"}); err == nil {
		t.Fatal("expected ErrCredentialsNotMigrated without cipher")
	}
	st.SetCipher(fakeCipher{})
	acc, err := st.SaveAIAccount(SaveAIAccountInput{Name: "a", Provider: "deepseek", APIKey: "secret-key"})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(st.Path("dox-config.json"))
	if !strings.Contains(string(b), `"encryptedKey": "enc:FAKE:secret-key"`) {
		t.Fatalf("key not stored: %s", b)
	}
	// update with empty key preserves old ciphertext
	if _, err := st.SaveAIAccount(SaveAIAccountInput{ID: acc.ID, Name: "renamed", Provider: "deepseek"}); err != nil {
		t.Fatal(err)
	}
	provider, key, err := st.ResolveAIKey(acc.ID)
	if err != nil || provider != "deepseek" || key != "secret-key" {
		t.Fatalf("resolve key = %q %q %v", provider, key, err)
	}
	list, _ := st.ListAIAccounts()
	if len(list) != 1 || list[0].Name != "renamed" {
		t.Fatalf("list = %+v", list)
	}
	if err := st.DeleteAIAccount(acc.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := st.ListAIAccounts(); len(list) != 0 {
		t.Fatalf("after delete = %+v", list)
	}
}

func TestSnippetsCRUD(t *testing.T) {
	st := New(t.TempDir())
	all, err := st.ListSnippets()
	if err != nil || len(all) != 0 {
		t.Fatalf("initial snippets = %v err=%v", all, err)
	}
	s, err := st.SaveSnippet(CommandSnippet{Name: "  ", Command: "echo hello"})
	if err != nil {
		t.Fatal(err)
	}
	if s.ID == "" || s.Name != "echo hello" {
		t.Fatalf("saved = %+v", s)
	}
	s2, err := st.SaveSnippet(CommandSnippet{ID: s.ID, Name: "greet", Command: "echo hi"})
	if err != nil || s2.ID != s.ID || s2.Name != "greet" {
		t.Fatalf("updated = %+v err=%v", s2, err)
	}
	all, _ = st.ListSnippets()
	if len(all) != 1 || all[0].Command != "echo hi" {
		t.Fatalf("list = %+v", all)
	}
	if err := st.DeleteSnippet(s.ID); err != nil {
		t.Fatal(err)
	}
	all, _ = st.ListSnippets()
	if len(all) != 0 {
		t.Fatalf("after delete = %+v", all)
	}
}

func TestKnownHosts(t *testing.T) {
	st := New(t.TempDir())
	if _, ok, err := st.GetHostFingerprint("h", 22); err != nil || ok {
		t.Fatalf("initial = ok=%v err=%v", ok, err)
	}
	if err := st.SetHostFingerprint("h", 22, "SHA256:abc"); err != nil {
		t.Fatal(err)
	}
	fp, ok, err := st.GetHostFingerprint("h", 22)
	if err != nil || !ok || fp != "SHA256:abc" {
		t.Fatalf("get = %q %v %v", fp, ok, err)
	}
}

func TestCorruptFileReturnsError(t *testing.T) {
	dir := t.TempDir()
	st := New(dir)
	if err := os.WriteFile(filepath.Join(dir, "dox-config.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ListSessions(); err == nil {
		t.Fatal("expected parse error for corrupt file")
	}
}
