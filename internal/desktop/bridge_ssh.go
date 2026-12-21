package desktop

import (
	"encoding/json"
	"fmt"

	"github.com/xxipv6/Dox/internal/sshsvc"
)

type sshAuthWire struct {
	Type           string `json:"type"`
	Password       string `json:"password"`
	PrivateKeyPath string `json:"privateKeyPath"`
	Passphrase     string `json:"passphrase"`
}

type sshConfigWire struct {
	Host       string      `json:"host"`
	Port       int         `json:"port"`
	Username   string      `json:"username"`
	Auth       sshAuthWire `json:"auth"`
	JumpHostID string      `json:"jumpHostId"`
}

func (b *DoxBridge) sshConnect(args []json.RawMessage) (string, error) {
	raw, err := argRequired(args, 0)
	if err != nil {
		return "", err
	}
	var w sshConfigWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return "", fmt.Errorf("连接配置无效: %w", err)
	}
	term, err := argTerm(args, 1)
	if err != nil {
		return "", err
	}
	savedID := ""
	if len(args) > 2 && len(args[2]) > 0 && string(args[2]) != "null" {
		var opts struct {
			SavedSessionID string `json:"savedSessionId"`
		}
		_ = json.Unmarshal(args[2], &opts)
		savedID = opts.SavedSessionID
	}
	if w.Host == "" || w.Username == "" {
		return "", fmt.Errorf("主机或用户名不能为空")
	}
	port := w.Port
	if port <= 0 {
		port = 22
	}
	authType := w.Auth.Type
	if authType == "" {
		authType = "password"
		if w.Auth.PrivateKeyPath != "" {
			authType = "key"
		}
	}
	cfg := sshsvc.Config{
		Host: w.Host, Port: port, Username: w.Username, AuthType: authType,
		Password: w.Auth.Password, PrivateKeyPath: w.Auth.PrivateKeyPath,
		Passphrase: w.Auth.Passphrase, JumpHostID: w.JumpHostID,
	}
	id, err := b.ssh.ConnectWithConfig(cfg, term.Cols, term.Rows, savedID)
	if err != nil {
		return "", err
	}
	return jsonString(id)
}

func (b *DoxBridge) sshConnectSaved(args []json.RawMessage) (string, error) {
	savedID, err := argString(args, 0)
	if err != nil || savedID == "" {
		return "", fmt.Errorf("缺少已保存会话 id")
	}
	term, err := argTerm(args, 1)
	if err != nil {
		return "", err
	}
	id, err := b.ssh.ConnectSaved(savedID, term.Cols, term.Rows)
	if err != nil {
		return "", err
	}
	return jsonString(id)
}

func (b *DoxBridge) sshConnectTransport(args []json.RawMessage) (string, error) {
	savedID, err := argString(args, 0)
	if err != nil || savedID == "" {
		return "", fmt.Errorf("缺少已保存会话 id")
	}
	id, err := b.ssh.ConnectSavedTransport(savedID)
	if err != nil {
		return "", err
	}
	return jsonString(id)
}
