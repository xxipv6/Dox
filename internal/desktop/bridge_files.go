package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/xxipv6/Dox/internal/localfs"
)

func isLocalID(id string) bool { return strings.HasPrefix(id, "local-") }

func (b *DoxBridge) nativeLocal(sessionID, logical string) string {
	return b.paths.ToNative(sessionID, logical)
}

func (b *DoxBridge) logicalLocal(sessionID, native string) string {
	return b.paths.FromNative(sessionID, native)
}

func (b *DoxBridge) applyWindowTheme(raw json.RawMessage) {
	var s struct {
		UITheme string `json:"uiTheme"`
	}
	_ = json.Unmarshal(raw, &s)
	dark := s.UITheme == "dark" || (s.UITheme == "system" && SystemPrefersDark())
	colour := application.NewRGB(248, 250, 255)
	if dark {
		colour = application.NewRGB(11, 18, 32)
	}
	if w := b.getWindow(); w != nil {
		w.SetBackgroundColour(colour)
	}
}

func (b *DoxBridge) refreshAI() {
	// wired once the AI usage service lands; no-op keeps save/delete responsive.
	if b.ai != nil {
		go b.ai.RefreshAsync()
	}
}

// ---- local file operations (renderer sees the same API for local/SSH/container) ----

func (b *DoxBridge) sftpList(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	dir, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		entries, err := localfs.List(b.nativeLocal(sessionID, dir))
		if err != nil {
			return "", err
		}
		if b.paths.IsWSL(sessionID) {
			for i := range entries {
				entries[i].Path = path.Join(dir, entries[i].Name)
			}
		}
		return jsonString(entries)
	}
	return b.sshSFTPList(sessionID, dir, args)
}

func (b *DoxBridge) sftpRealpath(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		if b.paths.IsWSL(sessionID) && p == "." {
			home, err := b.paths.WSLHome(sessionID)
			if err != nil {
				return "", err
			}
			return jsonString(home)
		}
		resolved, err := localfs.Realpath(b.nativeLocal(sessionID, p))
		if err != nil {
			return "", err
		}
		return jsonString(b.logicalLocal(sessionID, resolved))
	}
	return b.sshSFTPRealpath(sessionID, p, args)
}

func (b *DoxBridge) sftpStat(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		st := localfs.Stat(b.nativeLocal(sessionID, p))
		if st == nil {
			return "null", nil
		}
		return jsonString(st)
	}
	return b.sshSFTPStat(sessionID, p, args)
}

func (b *DoxBridge) sftpMkdir(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		_, mount := localfs.WslWindowsMountToNative(p)
		enforceWinName := !b.paths.IsWSL(sessionID) || mount
		if err := localfs.Mkdir(b.nativeLocal(sessionID, p), enforceWinName); err != nil {
			return "", err
		}
		return "null", nil
	}
	return b.sshSFTPMkdir(sessionID, p, args)
}

func (b *DoxBridge) sftpRename(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	from, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	to, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		if err := localfs.Rename(b.nativeLocal(sessionID, from), b.nativeLocal(sessionID, to)); err != nil {
			return "", err
		}
		return "null", nil
	}
	return b.sshSFTPRename(sessionID, from, to, args)
}

func (b *DoxBridge) sftpDelete(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	isDir := argBool(args, 2)
	if isLocalID(sessionID) {
		if err := localfs.Remove(b.nativeLocal(sessionID, p), isDir); err != nil {
			return "", err
		}
		return "null", nil
	}
	return b.sshSFTPDelete(sessionID, p, isDir, args)
}

type deleteTarget struct {
	Path  string `json:"path"`
	IsDir bool   `json:"isDir"`
}

func (b *DoxBridge) sftpDeleteMany(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	raw, err := argRequired(args, 1)
	if err != nil {
		return "", err
	}
	var targets []deleteTarget
	if err := json.Unmarshal(raw, &targets); err != nil {
		return "", fmt.Errorf("批量删除参数无效: %w", err)
	}
	if isLocalID(sessionID) {
		for _, t := range targets {
			if err := localfs.Remove(b.nativeLocal(sessionID, t.Path), t.IsDir); err != nil {
				return "", err
			}
		}
		return "null", nil
	}
	return b.sshSFTPDeleteMany(sessionID, targets, args)
}

func (b *DoxBridge) sftpCopyWithin(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	sources, err := argStringSlice(args, 1)
	if err != nil {
		return "", err
	}
	destDir, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	if len(sources) == 0 {
		return "null", nil
	}
	if isLocalID(sessionID) {
		nativeSources := make([]string, 0, len(sources))
		for _, s := range sources {
			nativeSources = append(nativeSources, b.nativeLocal(sessionID, s))
		}
		if err := localfs.CopyWithin(nativeSources, b.nativeLocal(sessionID, destDir)); err != nil {
			return "", err
		}
		return "null", nil
	}
	return b.sshSFTPCopyWithin(sessionID, sources, destDir)
}

func (b *DoxBridge) sftpReadText(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		content, err := localfs.ReadText(b.nativeLocal(sessionID, p))
		if err != nil {
			return "", err
		}
		content.Path = b.logicalLocal(sessionID, content.Path)
		return jsonString(content)
	}
	return b.sshSFTPReadText(sessionID, p, args)
}

func (b *DoxBridge) sftpWriteText(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	content, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	expected := argOptInt64(args, 3)
	if isLocalID(sessionID) {
		mtime, err := localfs.WriteText(b.nativeLocal(sessionID, p), content, expected)
		if err != nil {
			return "", err
		}
		return jsonString(mtime)
	}
	return b.sshSFTPWriteText(sessionID, p, content, expected, args)
}

func (b *DoxBridge) sftpDiskUsage(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	p, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		usage := localfs.DiskUsage(b.nativeLocal(sessionID, p))
		if usage == nil {
			return "null", nil
		}
		return jsonString(usage)
	}
	return b.sshSFTPDiskUsage(sessionID, p, args)
}

func (b *DoxBridge) sftpArchive(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	paths, err := argStringSlice(args, 1)
	if err != nil {
		return "", err
	}
	if isLocalID(sessionID) {
		if b.paths.IsWSL(sessionID) {
			return "", errors.New("WSL 文件面板暂不支持打包")
		}
		if len(paths) == 0 {
			return "", errors.New("没有选中任何项")
		}
		target, err := localfs.Archive(paths)
		if err != nil {
			return "", err
		}
		return jsonString(target)
	}
	return b.sshSFTPArchive(sessionID, paths, args)
}

// ---- argument helpers specific to files ----

func argStringSlice(args []json.RawMessage, i int) ([]string, error) {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return nil, nil
	}
	var out []string
	if err := json.Unmarshal(args[i], &out); err != nil {
		return nil, fmt.Errorf("第 %d 个参数应为字符串数组", i+1)
	}
	return out, nil
}

func argOptInt64(args []json.RawMessage, i int) *int64 {
	if i >= len(args) || len(args[i]) == 0 || string(args[i]) == "null" {
		return nil
	}
	var v int64
	if err := json.Unmarshal(args[i], &v); err != nil {
		return nil
	}
	return &v
}
