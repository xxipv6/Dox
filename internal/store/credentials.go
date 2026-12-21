package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
)

// ResolvedConnection contains decrypted credentials for internal connection use only.
// It must never be returned to the renderer.
type ResolvedConnection struct {
	ID             string
	Name           string
	Host           string
	Port           int
	Username       string
	AuthType       string
	Password       string
	PrivateKeyPath string
	Passphrase     string
	JumpHostID     string
}

// ResolveConnection decrypts a saved session's credentials in-process (for SSH connect/reconnect).
func (d *Dir) ResolveConnection(id string) (ResolvedConnection, error) {
	d.mu.Lock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		d.mu.Unlock()
		return ResolvedConnection{}, err
	}
	records, err := d.sessionsLocked(doc)
	d.mu.Unlock()
	if err != nil {
		return ResolvedConnection{}, err
	}
	var rec *storedSession
	for i := range records {
		if records[i].ID == id {
			rec = &records[i]
			break
		}
	}
	if rec == nil {
		return ResolvedConnection{}, fmt.Errorf("会话不存在: %s", id)
	}
	out := ResolvedConnection{
		ID: rec.ID, Name: rec.Name, Host: rec.Host, Port: rec.Port, Username: rec.Username,
		AuthType: rec.AuthType, PrivateKeyPath: rec.PrivateKeyPath, JumpHostID: rec.JumpHostID,
	}
	cipher := d.getCipher()
	if rec.AuthType == "password" {
		if rec.EncryptedPassword == "" {
			return ResolvedConnection{}, errors.New("该会话未保存密码")
		}
		if cipher == nil {
			return ResolvedConnection{}, ErrCredentialsNotMigrated
		}
		pw, err := cipher.Decrypt(rec.EncryptedPassword)
		if err != nil {
			return ResolvedConnection{}, err
		}
		out.Password = pw
	} else {
		if rec.PrivateKeyPath == "" {
			return ResolvedConnection{}, errors.New("该会话未配置私钥路径")
		}
		if rec.EncryptedPassphrase != "" {
			if cipher == nil {
				return ResolvedConnection{}, ErrCredentialsNotMigrated
			}
			pass, err := cipher.Decrypt(rec.EncryptedPassphrase)
			if err != nil {
				return ResolvedConnection{}, err
			}
			out.Passphrase = pass
		}
	}
	return out, nil
}

// AIAccountSummary is the public view of an AI account (never exposes encryptedKey).
type AIAccountSummary struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
}

type storedAIAccount struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Provider     string `json:"provider"`
	EncryptedKey string `json:"encryptedKey"`
}

type SaveAIAccountInput struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Provider string `json:"provider"`
	APIKey   string `json:"apiKey"`
}

// ListAIAccounts returns public account summaries without encryptedKey.
func (d *Dir) ListAIAccounts() ([]AIAccountSummary, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return nil, err
	}
	records, err := decodeKey(doc, "aiAccounts", []storedAIAccount{})
	if err != nil {
		return nil, err
	}
	out := make([]AIAccountSummary, 0, len(records))
	for _, r := range records {
		out = append(out, AIAccountSummary{ID: r.ID, Name: r.Name, Provider: r.Provider})
	}
	return out, nil
}

func (d *Dir) SaveAIAccount(input SaveAIAccountInput) (AIAccountSummary, error) {
	var encKey string
	if input.APIKey != "" {
		cipher := d.getCipher()
		if cipher == nil {
			return AIAccountSummary{}, ErrCredentialsNotMigrated
		}
		enc, err := cipher.Encrypt(input.APIKey)
		if err != nil {
			return AIAccountSummary{}, fmt.Errorf("保存 API Key 失败: %w", err)
		}
		encKey = enc
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return AIAccountSummary{}, err
	}
	records, err := decodeKey(doc, "aiAccounts", []storedAIAccount{})
	if err != nil {
		return AIAccountSummary{}, err
	}
	idx := -1
	if input.ID != "" {
		for i := range records {
			if records[i].ID == input.ID {
				idx = i
				break
			}
		}
	}
	id := uuid.NewString()
	if idx >= 0 {
		id = records[idx].ID
	}
	name := strings.TrimSpace(input.Name)
	if name == "" {
		name = input.Provider
	}
	account := storedAIAccount{ID: id, Name: name, Provider: input.Provider, EncryptedKey: encKey}
	if idx >= 0 {
		if account.EncryptedKey == "" {
			account.EncryptedKey = records[idx].EncryptedKey
		}
		records[idx] = account
	} else {
		records = append(records, account)
	}
	raw, err := json.Marshal(records)
	if err != nil {
		return AIAccountSummary{}, err
	}
	doc["aiAccounts"] = raw
	if err := d.writeFile("dox-config.json", doc); err != nil {
		return AIAccountSummary{}, err
	}
	return AIAccountSummary{ID: id, Name: name, Provider: input.Provider}, nil
}

func (d *Dir) DeleteAIAccount(id string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	doc, err := d.readFile("dox-config.json")
	if err != nil {
		return err
	}
	records, err := decodeKey(doc, "aiAccounts", []storedAIAccount{})
	if err != nil {
		return err
	}
	next := make([]storedAIAccount, 0, len(records))
	for _, r := range records {
		if r.ID != id {
			next = append(next, r)
		}
	}
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	doc["aiAccounts"] = raw
	return d.writeFile("dox-config.json", doc)
}

// ResolveAIKey decrypts an account's API key for the AI usage query service.
func (d *Dir) ResolveAIKey(id string) (provider string, apiKey string, err error) {
	d.mu.Lock()
	doc, readErr := d.readFile("dox-config.json")
	d.mu.Unlock()
	if readErr != nil {
		return "", "", readErr
	}
	records, err := decodeKey(doc, "aiAccounts", []storedAIAccount{})
	if err != nil {
		return "", "", err
	}
	var rec *storedAIAccount
	for i := range records {
		if records[i].ID == id {
			rec = &records[i]
			break
		}
	}
	if rec == nil || rec.EncryptedKey == "" {
		return "", "", fmt.Errorf("AI 账号不存在或未配置 key: %s", id)
	}
	cipher := d.getCipher()
	if cipher == nil {
		return "", "", ErrCredentialsNotMigrated
	}
	key, err := cipher.Decrypt(rec.EncryptedKey)
	if err != nil {
		return "", "", err
	}
	return rec.Provider, key, nil
}
