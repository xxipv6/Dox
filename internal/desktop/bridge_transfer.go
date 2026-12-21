package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/xxipv6/Dox/internal/transfer"
)

type droppedFile struct {
	Path string `json:"path"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type downloadRequest struct {
	RemotePath string `json:"remotePath"`
	Name       string `json:"name"`
	IsDir      bool   `json:"isDir"`
}

func defaultDialogDir(sub string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	dir := filepath.Join(home, sub)
	if st, err := os.Stat(dir); err == nil && st.IsDir() {
		return dir
	}
	return home
}

func (b *DoxBridge) openDialog(opts *application.OpenFileDialogOptions) ([]string, error) {
	if b.app == nil {
		return nil, errors.New("应用尚未就绪")
	}
	if opts.Window == nil {
		opts.Window = b.getWindow()
	}
	return b.app.Dialog.OpenFileWithOptions(opts).PromptForMultipleSelection()
}

func (b *DoxBridge) pickFolder(title, defaultDir string) (string, error) {
	if b.app == nil {
		return "", errors.New("应用尚未就绪")
	}
	opts := &application.OpenFileDialogOptions{
		Title:                title,
		Directory:            defaultDir,
		CanChooseDirectories: true,
		CanChooseFiles:       false,
		CanCreateDirectories: true,
		Window:               b.getWindow(),
	}
	return b.app.Dialog.OpenFileWithOptions(opts).PromptForSingleSelection()
}

func (b *DoxBridge) saveDialog(title, defaultDir, defaultName string) (string, error) {
	if b.app == nil {
		return "", errors.New("应用尚未就绪")
	}
	opts := &application.SaveFileDialogOptions{
		Title:                title,
		Directory:            defaultDir,
		Filename:             defaultName,
		CanCreateDirectories: true,
		Window:               b.getWindow(),
	}
	return b.app.Dialog.SaveFileWithOptions(opts).PromptForSingleSelection()
}

func (b *DoxBridge) transferPickUpload(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	remoteDir, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	container, _ := argString(args, 2)
	local := isLocalID(sessionID)
	title := "选择要上传的文件"
	if local {
		title = "选择要复制进当前目录的文件"
	}
	paths, err := b.openDialog(&application.OpenFileDialogOptions{
		Title:                   title,
		CanChooseFiles:          true,
		CanChooseDirectories:    false,
		AllowsMultipleSelection: true,
	})
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return "[]", nil
	}
	if local {
		return b.localCopyResult(sessionID, paths, remoteDir)
	}
	return b.enqueueUploads(sessionID, remoteDir, container, paths)
}

func (b *DoxBridge) localCopyResult(sessionID string, paths []string, destDir string) (string, error) {
	tasks, err := b.tr.EnqueueLocalCopy(sessionID, paths, destDir)
	if err != nil {
		return "", err
	}
	return jsonString(tasks)
}

func (b *DoxBridge) enqueueUploads(sessionID, remoteDir, container string, paths []string) (string, error) {
	var created []transfer.Task
	var firstErr error
	for _, p := range paths {
		var tasks []transfer.Task
		var err error
		if container != "" {
			tasks, err = b.enqueueContainerUpload(sessionID, container, p, remoteDir)
		} else {
			tasks, err = b.tr.EnqueueUpload(sessionID, p, remoteDir)
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		created = append(created, tasks...)
	}
	if len(created) == 0 && firstErr != nil {
		return "", firstErr
	}
	if created == nil {
		created = []transfer.Task{}
	}
	return jsonString(created)
}

func (b *DoxBridge) transferEnqueueDropped(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	remoteDir, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	raw, err := argRequired(args, 2)
	if err != nil {
		return "", err
	}
	var files []droppedFile
	if err := json.Unmarshal(raw, &files); err != nil {
		return "", fmt.Errorf("拖拽文件参数无效: %w", err)
	}
	container, _ := argString(args, 3)
	paths := make([]string, 0, len(files))
	for _, f := range files {
		if f.Path != "" {
			paths = append(paths, f.Path)
		}
	}
	if isLocalID(sessionID) {
		return b.localCopyResult(sessionID, paths, remoteDir)
	}
	return b.enqueueUploads(sessionID, remoteDir, container, paths)
}

func (b *DoxBridge) transferDownload(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	remotePath, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	fileName, _ := argString(args, 2)
	container, _ := argString(args, 3)
	if isLocalID(sessionID) {
		destDir, err := b.pickFolder("复制到（所选目录内）", defaultDialogDir("Documents"))
		if err != nil {
			return "", err
		}
		if destDir == "" {
			return "[]", nil
		}
		return b.localCopyResult(sessionID, []string{remotePath}, destDir)
	}
	if fileName == "" {
		fileName = filepath.Base(strings.ReplaceAll(remotePath, "\\", "/"))
	}
	sanitized := sanitizeName(fileName)
	dest, err := b.saveDialog("下载到", defaultDialogDir("Downloads"), sanitized)
	if err != nil {
		return "", err
	}
	if dest == "" {
		return "null", nil
	}
	if container != "" {
		task, err := b.enqueueContainerDownload(sessionID, container, remotePath, dest)
		if err != nil {
			return "", err
		}
		return jsonString(task)
	}
	task, err := b.tr.EnqueueDownload(sessionID, remotePath, dest)
	if err != nil {
		return "", err
	}
	return jsonString(task)
}

func (b *DoxBridge) transferDownloadDir(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	remotePath, err := argString(args, 1)
	if err != nil {
		return "", err
	}
	container, _ := argString(args, 2)
	local := isLocalID(sessionID)
	title := "选择保存位置（文件夹将下载到所选目录内）"
	defDir := defaultDialogDir("Downloads")
	if local {
		title = "复制到（所选目录内）"
		defDir = defaultDialogDir("Documents")
	}
	dir, err := b.pickFolder(title, defDir)
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "[]", nil
	}
	if local {
		return b.localCopyResult(sessionID, []string{remotePath}, dir)
	}
	if container != "" {
		tasks, err := b.enqueueContainerDownloadDir(sessionID, container, remotePath, dir)
		if err != nil {
			return "", err
		}
		return jsonString(tasks)
	}
	tasks, err := b.tr.EnqueueDownloadDir(sessionID, remotePath, dir)
	if err != nil {
		return "", err
	}
	return jsonString(tasks)
}

func (b *DoxBridge) transferDownloadMany(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	raw, err := argRequired(args, 1)
	if err != nil {
		return "", err
	}
	var items []downloadRequest
	if err := json.Unmarshal(raw, &items); err != nil {
		return "", fmt.Errorf("批量下载参数无效: %w", err)
	}
	container, _ := argString(args, 2)
	dir, err := b.pickFolder(fmt.Sprintf("选择保存位置（%d 项将下载到所选目录内）", len(items)), defaultDialogDir("Downloads"))
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "[]", nil
	}
	if isLocalID(sessionID) {
		paths := make([]string, 0, len(items))
		for _, it := range items {
			paths = append(paths, it.RemotePath)
		}
		return b.localCopyResult(sessionID, paths, dir)
	}
	created := []transfer.Task{}
	var firstErr error
	for _, it := range items {
		if container != "" {
			if it.IsDir {
				tasks, err := b.enqueueContainerDownloadDir(sessionID, container, it.RemotePath, dir)
				if err != nil && firstErr == nil {
					firstErr = err
				}
				created = append(created, tasks...)
			} else {
				task, err := b.enqueueContainerDownload(sessionID, container, it.RemotePath, filepath.Join(dir, sanitizeName(it.Name)))
				if err != nil && firstErr == nil {
					firstErr = err
				}
				if task != nil {
					created = append(created, *task)
				}
			}
			continue
		}
		if it.IsDir {
			tasks, err := b.tr.EnqueueDownloadDir(sessionID, it.RemotePath, dir)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			created = append(created, tasks...)
		} else {
			task, err := b.tr.EnqueueDownload(sessionID, it.RemotePath, filepath.Join(dir, sanitizeName(it.Name)))
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if task != nil {
				created = append(created, *task)
			}
		}
	}
	if len(created) == 0 && firstErr != nil {
		return "", firstErr
	}
	return jsonString(created)
}

func (b *DoxBridge) transferDownloadTo(args []json.RawMessage) (string, error) {
	sessionID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	raw, err := argRequired(args, 1)
	if err != nil {
		return "", err
	}
	var items []downloadRequest
	if err := json.Unmarshal(raw, &items); err != nil {
		return "", fmt.Errorf("下载参数无效: %w", err)
	}
	localDir, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	created := []transfer.Task{}
	var firstErr error
	for _, it := range items {
		if it.IsDir {
			tasks, err := b.tr.EnqueueDownloadDir(sessionID, it.RemotePath, localDir)
			if err != nil && firstErr == nil {
				firstErr = err
			}
			created = append(created, tasks...)
		} else {
			task, err := b.tr.EnqueueDownload(sessionID, it.RemotePath, filepath.Join(localDir, sanitizeName(it.Name)))
			if err != nil && firstErr == nil {
				firstErr = err
			}
			if task != nil {
				created = append(created, *task)
			}
		}
	}
	if len(created) == 0 && firstErr != nil {
		return "", firstErr
	}
	return jsonString(created)
}

func (b *DoxBridge) transferServerCopy(args []json.RawMessage) (string, error) {
	srcID, err := argString(args, 0)
	if err != nil {
		return "", err
	}
	paths, err := argStringSlice(args, 1)
	if err != nil {
		return "", err
	}
	dstID, err := argString(args, 2)
	if err != nil {
		return "", err
	}
	dstDir, err := argString(args, 3)
	if err != nil {
		return "", err
	}
	allowP2p := argBool(args, 4)
	tasks, err := b.tr.EnqueueServerCopy(srcID, paths, dstID, dstDir, allowP2p)
	if err != nil {
		return "", err
	}
	return jsonString(tasks)
}

func sanitizeName(name string) string {
	if name == "" {
		return "download"
	}
	if runtime.GOOS != "windows" {
		if name == "." || name == ".." {
			return "download"
		}
		return name
	}
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), ". ")
	if out == "" || out == "." || out == ".." {
		return "download"
	}
	reserved := []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}
	upper := strings.ToUpper(strings.Split(out, ".")[0])
	for _, res := range reserved {
		if upper == res {
			return "_" + out
		}
	}
	return out
}
