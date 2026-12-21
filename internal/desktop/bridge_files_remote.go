package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pkg/sftp"

	"github.com/xxipv6/Dox/internal/localfs"
	"github.com/xxipv6/Dox/internal/sshsvc"
)

const maxEditableBytes = 2 * 1024 * 1024

func formatSize(bytes int64) string {
	if bytes < 1024 {
		return fmt.Sprintf("%d B", bytes)
	}
	units := []string{"KB", "MB", "GB", "TB"}
	value := float64(bytes) / 1024
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}

// shQuote safely single-quotes one argument for POSIX /bin/sh.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// shellRun wraps a script for /bin/sh regardless of the remote login shell.
func shellRun(script string) string { return "/bin/sh -c " + shQuote(script) }

func isExit127(err error) bool {
	var ee *sshsvc.ExitError
	if errors.As(err, &ee) {
		return ee.Result.Code == 127
	}
	return false
}

func assertRecursiveDeleteSafe(p string) error {
	segs := 0
	for _, s := range strings.Split(p, "/") {
		if s != "" {
			segs++
		}
	}
	if !strings.HasPrefix(p, "/") || segs < 2 {
		return fmt.Errorf("拒绝递归删除过浅的路径: %s", p)
	}
	return nil
}

func (b *DoxBridge) sftpFor(sessionID string) (*sftp.Client, error) {
	return b.ssh.SFTP(sessionID)
}

func sortFileEntries(entries []localfs.FileEntry) {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir != entries[j].IsDir {
			return entries[i].IsDir
		}
		a, b := strings.ToLower(entries[i].Name), strings.ToLower(entries[j].Name)
		if a != b {
			return a < b
		}
		return entries[i].Name < entries[j].Name
	})
}

func (b *DoxBridge) sshSFTPList(sessionID, dir string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		return b.containerFS("fs_list", sessionID, container, map[string]any{"path": dir}, func(raw json.RawMessage, err error) (string, error) {
			if err != nil {
				return "", err
			}
			var res struct {
				Entries []struct {
					Name      string `json:"name"`
					IsDir     bool   `json:"is_dir"`
					IsSymlink bool   `json:"is_symlink"`
					Size      int64  `json:"size"`
					Mtime     int64  `json:"mtime"`
				} `json:"entries"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return "", err
			}
			entries := make([]localfs.FileEntry, 0, len(res.Entries))
			for _, e := range res.Entries {
				entries = append(entries, localfs.FileEntry{
					Name: e.Name, Path: path.Join(dir, e.Name), IsDir: e.IsDir,
					IsSymlink: e.IsSymlink, Size: e.Size, Mtime: e.Mtime,
				})
			}
			sortFileEntries(entries)
			return jsonString(entries)
		})
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	items, err := sc.ReadDir(dir)
	if err != nil {
		return "", err
	}
	entries := make([]localfs.FileEntry, 0, len(items))
	for _, fi := range items {
		name := fi.Name()
		if name == "." || name == ".." {
			continue
		}
		mode := fi.Mode()
		entries = append(entries, localfs.FileEntry{
			Name:      name,
			Path:      path.Join(dir, name),
			IsDir:     mode.IsDir(),
			IsSymlink: mode&os.ModeSymlink != 0,
			Size:      fi.Size(),
			Mtime:     fi.ModTime().Unix(),
		})
	}
	sortFileEntries(entries)
	return jsonString(entries)
}

func (b *DoxBridge) sshSFTPRealpath(sessionID, p string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		out := p
		if p == "." {
			out = "/"
		}
		return jsonString(out)
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	resolved, err := sc.RealPath(p)
	if err != nil {
		return "", err
	}
	return jsonString(resolved)
}

func (b *DoxBridge) sshSFTPStat(sessionID, p string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		return b.containerFS("fs_stat", sessionID, container, map[string]any{"path": p}, func(raw json.RawMessage, err error) (string, error) {
			if err != nil {
				return "null", nil
			}
			var res struct {
				IsDir bool  `json:"is_dir"`
				Size  int64 `json:"size"`
				Mtime int64 `json:"mtime"`
			}
			if err := json.Unmarshal(raw, &res); err != nil {
				return "null", nil
			}
			return jsonString(map[string]any{"isDir": res.IsDir, "mtime": res.Mtime, "size": res.Size})
		})
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "null", nil
	}
	fi, err := sc.Stat(p)
	if err != nil {
		return "null", nil
	}
	return jsonString(map[string]any{"isDir": fi.Mode().IsDir(), "mtime": fi.ModTime().Unix(), "size": fi.Size()})
}

func (b *DoxBridge) sshSFTPMkdir(sessionID, p string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		return b.containerFS("fs_mkdir", sessionID, container, map[string]any{"path": p}, noopResult)
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	if err := sc.MkdirAll(p); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) sshSFTPRename(sessionID, from, to string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 3)
	if container != "" {
		return b.containerFS("fs_rename", sessionID, container, map[string]any{"from": from, "to": to}, noopResult)
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	if err := sc.Rename(from, to); err != nil {
		return "", err
	}
	return "null", nil
}

func (b *DoxBridge) sshSFTPDelete(sessionID, p string, isDir bool, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 3)
	if container != "" {
		return b.containerFS("fs_delete", sessionID, container, map[string]any{"path": p, "recursive": isDir}, noopResult)
	}
	client := b.ssh.Client(sessionID)
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	if !isDir {
		if err := sc.Remove(p); err != nil {
			return "", err
		}
		return "null", nil
	}
	if client != nil {
		if err := assertRecursiveDeleteSafe(p); err != nil {
			return "", err
		}
		if _, err := sshsvc.RunCapture(client, shellRun("rm -rf -- "+shQuote(p)), 10*time.Minute, 1024*1024); err == nil {
			return "null", nil
		} else if !isExit127(err) {
			return "", err
		}
	}
	if err := removeRecursiveSFTP(sc, p); err != nil {
		return "", err
	}
	return "null", nil
}

func removeRecursiveSFTP(sc *sftp.Client, p string) error {
	items, err := sc.ReadDir(p)
	if err != nil {
		return err
	}
	for _, item := range items {
		name := item.Name()
		if name == "." || name == ".." {
			continue
		}
		child := path.Join(p, name)
		mode := item.Mode()
		if mode&os.ModeSymlink != 0 || !mode.IsDir() {
			if err := sc.Remove(child); err != nil {
				return err
			}
		} else if err := removeRecursiveSFTP(sc, child); err != nil {
			return err
		}
	}
	return sc.RemoveDirectory(p)
}

func (b *DoxBridge) sshSFTPDeleteMany(sessionID string, targets []deleteTarget, args []json.RawMessage) (string, error) {
	// targets is the second wire arg
	container := ""
	if len(args) > 2 {
		container, _ = argString(args, 2)
	}
	if container != "" {
		for _, t := range targets {
			if _, err := b.sshSFTPDelete(sessionID, t.Path, t.IsDir, []json.RawMessage{
				mustJSON(sessionID), mustJSON(t.Path), mustJSON(t.IsDir), mustJSON(container),
			}); err != nil {
				return "", err
			}
		}
		return "null", nil
	}
	client := b.ssh.Client(sessionID)
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	if client != nil {
		for _, t := range targets {
			if t.IsDir {
				if err := assertRecursiveDeleteSafe(t.Path); err != nil {
					return "", err
				}
			}
		}
		for i := 0; i < len(targets); i += 100 {
			end := i + 100
			if end > len(targets) {
				end = len(targets)
			}
			parts := make([]string, 0, end-i)
			for _, t := range targets[i:end] {
				parts = append(parts, shQuote(t.Path))
			}
			if _, err := sshsvc.RunCapture(client, shellRun("rm -rf -- "+strings.Join(parts, " ")), 10*time.Minute, 1024*1024); err != nil {
				if isExit127(err) {
					goto fallback
				}
				return "", err
			}
		}
		return "null", nil
	}
fallback:
	for _, t := range targets {
		if !t.IsDir {
			if err := sc.Remove(t.Path); err != nil {
				return "", err
			}
		} else if err := removeRecursiveSFTP(sc, t.Path); err != nil {
			return "", err
		}
	}
	return "null", nil
}

func (b *DoxBridge) sshSFTPCopyWithin(sessionID string, sources []string, destDir string) (string, error) {
	client := b.ssh.Client(sessionID)
	if client == nil {
		return "", errors.New("会话已断开，无法就地复制")
	}
	for i := 0; i < len(sources); i += 100 {
		end := i + 100
		if end > len(sources) {
			end = len(sources)
		}
		parts := make([]string, 0, end-i+1)
		for _, s := range sources[i:end] {
			parts = append(parts, shQuote(s))
		}
		cmd := shellRun("cp -a -- " + strings.Join(parts, " ") + " " + shQuote(destDir))
		if _, err := sshsvc.RunCapture(client, cmd, 10*time.Minute, 1024*1024); err != nil {
			if isExit127(err) {
				return "", errors.New("远端没有 cp 命令，无法就地复制")
			}
			return "", err
		}
	}
	return "null", nil
}

func (b *DoxBridge) sshSFTPReadText(sessionID, p string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		// 与本地/远端一致：先探大小，超限直接拒绝，避免大文件把整个 base64
		// 响应塞进 serve 通道和渲染进程
		if statRaw, err := b.containerFSCall("fs_stat", sessionID, container, map[string]any{"path": p}); err == nil {
			var st struct {
				Size int64 `json:"size"`
			}
			if json.Unmarshal(statRaw, &st) == nil && st.Size > maxEditableBytes {
				return "", fmt.Errorf("文件 %s 超过 %s 上限，无法在内置编辑器中打开。请用「下载」后本地查看。",
					formatSize(st.Size), formatSize(maxEditableBytes))
			}
		}
		res, err := b.containerFSCall("fs_read", sessionID, container, map[string]any{"path": p})
		if err != nil {
			return "", err
		}
		var out struct {
			Data   string `json:"data"`
			Size   int64  `json:"size"`
			Mtime  int64  `json:"mtime"`
			Binary bool   `json:"binary"`
		}
		if err := json.Unmarshal(res, &out); err != nil {
			return "", err
		}
		data, err := decodeBase64Tolerant(out.Data)
		if err != nil {
			return "", err
		}
		content := ""
		if !out.Binary {
			content = string(data)
		}
		return jsonString(localfs.RemoteFileContent{Path: p, Content: content, Size: out.Size, Mtime: out.Mtime, Binary: out.Binary})
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	fi, err := sc.Stat(p)
	if err != nil {
		return "", err
	}
	if fi.Size() > maxEditableBytes {
		return "", fmt.Errorf("文件 %s 超过 %s 上限，无法在内置编辑器中打开。请用「下载」后本地查看。",
			formatSize(fi.Size()), formatSize(maxEditableBytes))
	}
	f, err := sc.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf, err := io.ReadAll(io.LimitReader(f, maxEditableBytes+1))
	if err != nil {
		return "", err
	}
	binary := false
	for _, c := range buf {
		if c == 0 {
			binary = true
			break
		}
	}
	content := ""
	if !binary {
		content = string(buf)
	}
	return jsonString(localfs.RemoteFileContent{
		Path: p, Content: content, Size: fi.Size(), Mtime: fi.ModTime().Unix(), Binary: binary,
	})
}

func (b *DoxBridge) sshSFTPWriteText(sessionID, p, content string, expected *int64, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 4)
	if container != "" {
		var exp any
		if expected != nil {
			exp = *expected
		} else {
			exp = nil
		}
		res, err := b.containerFSCall("fs_write", sessionID, container, map[string]any{
			"path": p, "data": encodeBase64([]byte(content)), "expected_mtime": exp,
		})
		if err != nil {
			return "", err
		}
		var out struct {
			Mtime int64 `json:"mtime"`
		}
		if err := json.Unmarshal(res, &out); err != nil {
			return "", err
		}
		return jsonString(out.Mtime)
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	if expected != nil {
		if cur, err := sc.Stat(p); err == nil {
			if cur.ModTime().Unix() != *expected {
				return "", errors.New("该文件在你编辑期间已被外部修改。请关闭后重新打开确认最新内容，避免覆盖掉别人的改动。")
			}
		}
	}
	f, err := sc.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return "", err
	}
	if _, err := f.Write([]byte(content)); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	fi, err := sc.Stat(p)
	if err != nil {
		return "", err
	}
	return jsonString(fi.ModTime().Unix())
}

func (b *DoxBridge) sshSFTPDiskUsage(sessionID, p string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if container != "" {
		return b.containerFS("fs_usage", sessionID, container, map[string]any{"path": p}, func(raw json.RawMessage, err error) (string, error) {
			if err != nil {
				return "null", nil
			}
			return string(raw), nil
		})
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "null", nil
	}
	st, err := sc.StatVFS(p)
	if err != nil {
		return "null", nil
	}
	frsize := st.Frsize
	if frsize == 0 {
		frsize = st.Bsize
	}
	total := frsize * st.Blocks
	if total == 0 {
		return "null", nil
	}
	avail := frsize * st.Bavail
	used := total - frsize*st.Bfree
	return jsonString(map[string]any{"total": total, "used": used, "avail": avail})
}

func (b *DoxBridge) sshSFTPArchive(sessionID string, paths []string, args []json.RawMessage) (string, error) {
	container, _ := argString(args, 2)
	if len(paths) == 0 {
		return "", errors.New("没有选中任何项")
	}
	parent := path.Dir(paths[0])
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		if path.Dir(p) != parent {
			return "", errors.New("只能打包同一目录下的项")
		}
		names = append(names, path.Base(p))
	}
	base := archiveBaseName(names)
	if container != "" {
		target := base
		for n := 2; ; n++ {
			if _, err := b.containerFSCall("fs_stat", sessionID, container, map[string]any{"path": path.Join(parent, target)}); err != nil {
				break
			}
			target = withArchiveSuffix(base, n)
		}
		res, err := b.containerFSCall("fs_archive", sessionID, container, map[string]any{
			"parent": parent, "names": names, "target": path.Join(parent, target),
		})
		if err != nil {
			return "", err
		}
		var out struct {
			Path string `json:"path"`
		}
		if err := json.Unmarshal(res, &out); err != nil {
			return "", err
		}
		return jsonString(out.Path)
	}
	sc, err := b.sftpFor(sessionID)
	if err != nil {
		return "", err
	}
	client := b.ssh.Client(sessionID)
	if client == nil {
		return "", errors.New("会话已断开，无法打包")
	}
	target := base
	for n := 2; ; n++ {
		if _, err := sc.Stat(path.Join(parent, target)); err != nil {
			break
		}
		target = withArchiveSuffix(base, n)
	}
	if !strings.HasPrefix(parent, "/") {
		return "", fmt.Errorf("远端路径必须是绝对路径：%s", parent)
	}
	quotedNames := make([]string, len(names))
	for i, n := range names {
		quotedNames[i] = shQuote(n)
	}
	cmd := shellRun("cd " + shQuote(parent) + " && tar -czf " + shQuote(target) + " -- " + strings.Join(quotedNames, " "))
	if _, err := sshsvc.RunCapture(client, cmd, 5*time.Minute, 1024*1024); err != nil {
		return "", err
	}
	return jsonString(path.Join(parent, target))
}

func archiveBaseName(names []string) string {
	if len(names) == 1 {
		return names[0] + ".tar.gz"
	}
	return fmt.Sprintf("打包-%d项.tar.gz", len(names))
}

func withArchiveSuffix(name string, n int) string {
	if n < 2 {
		return name
	}
	return strings.TrimSuffix(name, ".tar.gz") + fmt.Sprintf("-%d.tar.gz", n)
}
