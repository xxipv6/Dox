// Package store persists desktop state in the same userData JSON files Electron used
// (electron-store layout), so a migrated desktop build reads existing user data.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// ErrCredentialsNotMigrated is returned when credential storage is unavailable
// (for example non-Windows platforms without a system keychain implementation).
// It refuses to write plaintext credentials.
var ErrCredentialsNotMigrated = errors.New("当前平台凭据加密不可用；现有密文会原样保留，请重新输入密码或更新凭据")

// UserDataDir resolves the Electron userData directory for Dox.
// DOX_USER_DATA_DIR overrides it (tests / smoke runs).
func UserDataDir() string {
	if v := os.Getenv("DOX_USER_DATA_DIR"); v != "" {
		return v
	}
	switch runtime.GOOS {
	case "windows":
		base := os.Getenv("APPDATA")
		if base == "" {
			base, _ = os.UserConfigDir()
		}
		return filepath.Join(base, "dox")
	case "darwin":
		home, _ := os.UserHomeDir()
		return filepath.Join(home, "Library", "Application Support", "dox")
	default:
		base := os.Getenv("XDG_CONFIG_HOME")
		if base == "" {
			home, _ := os.UserHomeDir()
			base = filepath.Join(home, ".config")
		}
		return filepath.Join(base, "dox")
	}
}

// Cipher encrypts/decrypts secrets with the platform credential store (OSCrypt/DPAPI).
type Cipher interface {
	Encrypt(plain string) (string, error)
	Decrypt(stored string) (string, error)
}

// Dir is a concurrency-safe facade over the dox-*.json files in one userData dir.
type Dir struct {
	dir    string
	mu     sync.Mutex
	cipher Cipher
}

func New(dir string) *Dir { return &Dir{dir: dir} }

// SetCipher installs the platform secret cipher used by SaveSession/SaveAIAccount.
func (d *Dir) SetCipher(c Cipher) {
	d.mu.Lock()
	d.cipher = c
	d.mu.Unlock()
}

func (d *Dir) getCipher() Cipher {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.cipher
}

func (d *Dir) Path(name string) string { return filepath.Join(d.dir, name) }

func (d *Dir) readFile(name string) (map[string]json.RawMessage, error) {
	b, err := os.ReadFile(d.Path(name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]json.RawMessage{}, nil
		}
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return map[string]json.RawMessage{}, nil
	}
	doc := map[string]json.RawMessage{}
	if err := json.Unmarshal(b, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", name, err)
	}
	return doc, nil
}

func (d *Dir) writeFile(name string, doc map[string]json.RawMessage) error {
	if err := os.MkdirAll(d.dir, 0o700); err != nil {
		return err
	}
	out, err := json.MarshalIndent(doc, "", "\t")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	tmp, err := os.CreateTemp(d.dir, "."+name+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := tmp.Write(out); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	_ = os.Chmod(tmpName, 0o600)
	return os.Rename(tmpName, d.Path(name))
}

// update loads a file, lets fn mutate it, and atomically writes it back.
func (d *Dir) update(name string, fn func(doc map[string]json.RawMessage) error) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile(name)
	if err != nil {
		return err
	}
	if err := fn(doc); err != nil {
		return err
	}
	return d.writeFile(name, doc)
}

func (d *Dir) getKey(name, key string) (json.RawMessage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile(name)
	if err != nil {
		return nil, err
	}
	raw := doc[key]
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	return append(json.RawMessage(nil), raw...), nil
}

func (d *Dir) setKey(name, key string, val json.RawMessage) error {
	if !json.Valid(val) {
		return fmt.Errorf("invalid json for %s/%s", name, key)
	}
	return d.update(name, func(doc map[string]json.RawMessage) error {
		doc[key] = append(json.RawMessage(nil), val...)
		return nil
	})
}

// ---- settings ----

func (d *Dir) GetSettings() (json.RawMessage, error) {
	return d.getKey("dox-settings.json", "settings")
}

func (d *Dir) SetSettings(raw json.RawMessage) error {
	return d.setKey("dox-settings.json", "settings", raw)
}

// ---- layout ----

type LayoutSnapshot struct {
	Tabs []LayoutTab `json:"tabs"`
}

type LayoutTab struct {
	Kind           string `json:"kind"`
	Title          string `json:"title"`
	CustomTitle    string `json:"customTitle,omitempty"`
	Split          string `json:"split"`
	PaneCount      int    `json:"paneCount"`
	Active         bool   `json:"active"`
	SavedSessionID string `json:"savedSessionId,omitempty"`
	Host           string `json:"host,omitempty"`
	Port           int    `json:"port,omitempty"`
	Username       string `json:"username,omitempty"`
	Cwd            string `json:"cwd,omitempty"`
	LocalShellID   string `json:"localShellId,omitempty"`
}

// GetLayout mirrors LayoutStore.get: malformed data must not prevent startup (returns nil).
func (d *Dir) GetLayout() (json.RawMessage, error) {
	raw, err := d.getKey("dox-layout.json", "layout")
	if err != nil || raw == nil {
		return nil, err
	}
	var snap LayoutSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil || snap.Tabs == nil {
		return nil, nil
	}
	return raw, nil
}

func (d *Dir) SetLayout(raw json.RawMessage) error {
	var snap LayoutSnapshot
	if err := json.Unmarshal(raw, &snap); err != nil {
		return fmt.Errorf("invalid layout snapshot: %w", err)
	}
	if snap.Tabs == nil {
		return errors.New("invalid layout snapshot: tabs must be an array")
	}
	return d.setKey("dox-layout.json", "layout", raw)
}

// ---- sessions / snippets / AI accounts (dox-config.json) ----

type SavedSession struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Username       string `json:"username"`
	AuthType       string `json:"authType"`
	PrivateKeyPath string `json:"privateKeyPath,omitempty"`
	Group          string `json:"group,omitempty"`
	JumpHostID     string `json:"jumpHostId,omitempty"`
}

type storedSession struct {
	SavedSession
	EncryptedPassword   string `json:"encryptedPassword,omitempty"`
	EncryptedPassphrase string `json:"encryptedPassphrase,omitempty"`
}

type SaveSessionInput struct {
	ID             string `json:"id"`
	Name           string `json:"name"`
	Host           string `json:"host"`
	Port           int    `json:"port"`
	Username       string `json:"username"`
	AuthType       string `json:"authType"`
	Password       string `json:"password"`
	PrivateKeyPath string `json:"privateKeyPath"`
	Passphrase     string `json:"passphrase"`
	Group          string `json:"group"`
	JumpHostID     string `json:"jumpHostId"`
}

type CommandSnippet struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Command string `json:"command"`
}

func decodeKey[T any](doc map[string]json.RawMessage, key string, fallback T) (T, error) {
	raw := doc[key]
	if len(raw) == 0 || string(raw) == "null" {
		return fallback, nil
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("parse %s: %w", key, err)
	}
	return out, nil
}

func (d *Dir) sessionsLocked(doc map[string]json.RawMessage) ([]storedSession, error) {
	return decodeKey(doc, "sessions", []storedSession{})
}

func (d *Dir) ListSessions() ([]SavedSession, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return nil, err
	}
	records, err := d.sessionsLocked(doc)
	if err != nil {
		return nil, err
	}
	out := make([]SavedSession, 0, len(records))
	for _, r := range records {
		out = append(out, r.SavedSession)
	}
	return out, nil
}

func (d *Dir) SaveSession(input SaveSessionInput) (SavedSession, error) {
	cipher := d.getCipher()
	if (input.Password != "" || input.Passphrase != "") && cipher == nil {
		return SavedSession{}, ErrCredentialsNotMigrated
	}
	var encPassword, encPassphrase string
	if input.Password != "" {
		enc, err := cipher.Encrypt(input.Password)
		if err != nil {
			return SavedSession{}, fmt.Errorf("保存密码失败: %w", err)
		}
		encPassword = enc
	}
	if input.Passphrase != "" {
		enc, err := cipher.Encrypt(input.Passphrase)
		if err != nil {
			return SavedSession{}, fmt.Errorf("保存私钥口令失败: %w", err)
		}
		encPassphrase = enc
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return SavedSession{}, err
	}
	records, err := d.sessionsLocked(doc)
	if err != nil {
		return SavedSession{}, err
	}
	idx := -1
	for i := range records {
		if input.ID != "" && records[i].ID == input.ID {
			idx = i
			break
		}
	}
	id := uuid.NewString()
	var existing *storedSession
	if idx >= 0 {
		id = records[idx].ID
		existing = &records[idx]
	}
	name := input.Name
	if name == "" {
		name = fmt.Sprintf("%s@%s", input.Username, input.Host)
	}
	saved := storedSession{
		SavedSession: SavedSession{
			ID: id, Name: name, Host: input.Host, Port: input.Port, Username: input.Username,
			AuthType: input.AuthType, PrivateKeyPath: input.PrivateKeyPath, Group: input.Group,
		},
		EncryptedPassword:   encPassword,
		EncryptedPassphrase: encPassphrase,
	}
	if existing != nil {
		if saved.EncryptedPassword == "" {
			saved.EncryptedPassword = existing.EncryptedPassword
		}
		if saved.EncryptedPassphrase == "" {
			saved.EncryptedPassphrase = existing.EncryptedPassphrase
		}
		if saved.PrivateKeyPath == "" {
			saved.PrivateKeyPath = existing.PrivateKeyPath
		}
	}
	if input.JumpHostID != "" && input.JumpHostID != id {
		saved.JumpHostID = input.JumpHostID
	}
	if idx >= 0 {
		records[idx] = saved
	} else {
		records = append(records, saved)
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return SavedSession{}, err
	}
	doc["sessions"] = raw
	if err := d.writeFile("dox-config.json", doc); err != nil {
		return SavedSession{}, err
	}
	return saved.SavedSession, nil
}

func (d *Dir) DeleteSession(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return err
	}
	records, err := d.sessionsLocked(doc)
	if err != nil {
		return err
	}
	next := make([]storedSession, 0, len(records))
	for _, r := range records {
		if r.ID != id {
			next = append(next, r)
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	doc["sessions"] = raw
	return d.writeFile("dox-config.json", doc)
}

func (d *Dir) ListSnippets() ([]CommandSnippet, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return nil, err
	}
	return decodeKey(doc, "snippets", []CommandSnippet{})
}

func (d *Dir) SaveSnippet(input CommandSnippet) (CommandSnippet, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return CommandSnippet{}, err
	}
	snippets, err := decodeKey(doc, "snippets", []CommandSnippet{})
	if err != nil {
		return CommandSnippet{}, err
	}
	idx := -1
	if input.ID != "" {
		for i := range snippets {
			if snippets[i].ID == input.ID {
				idx = i
				break
			}
		}
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = truncateRunes(input.Command, 30)
	}
	snippet := CommandSnippet{ID: input.ID, Name: name, Command: input.Command}
	if idx >= 0 {
		snippet.ID = snippets[idx].ID
		snippets[idx] = snippet
	} else {
		if snippet.ID == "" {
			snippet.ID = uuid.NewString()
		}
		snippets = append(snippets, snippet)
	}
	raw, err := json.Marshal(snippets)
	if err != nil {
		return CommandSnippet{}, err
	}
	doc["snippets"] = raw
	if err := d.writeFile("dox-config.json", doc); err != nil {
		return CommandSnippet{}, err
	}
	return snippet, nil
}

func (d *Dir) DeleteSnippet(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return err
	}
	snippets, err := decodeKey(doc, "snippets", []CommandSnippet{})
	if err != nil {
		return err
	}
	next := make([]CommandSnippet, 0, len(snippets))
	for _, s := range snippets {
		if s.ID != id {
			next = append(next, s)
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	doc["snippets"] = raw
	return d.writeFile("dox-config.json", doc)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// ---- known_hosts ----

func (d *Dir) GetHostFingerprint(host string, port int) (string, bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-known-hosts.json")
	if err != nil {
		return "", false, err
	}
	hosts, err := decodeKey(doc, "hosts", map[string]string{})
	if err != nil {
		return "", false, err
	}
	fp, ok := hosts[fmt.Sprintf("%s:%d", host, port)]
	return fp, ok, nil
}

func (d *Dir) SetHostFingerprint(host string, port int, fingerprint string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-known-hosts.json")
	if err != nil {
		return err
	}
	hosts, err := decodeKey(doc, "hosts", map[string]string{})
	if err != nil {
		return err
	}
	if hosts == nil {
		hosts = map[string]string{}
	}
	hosts[fmt.Sprintf("%s:%d", host, port)] = fingerprint
	raw, err := json.Marshal(hosts)
	if err != nil {
		return err
	}
	doc["hosts"] = raw
	return d.writeFile("dox-known-hosts.json", doc)
}
