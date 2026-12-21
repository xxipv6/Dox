// Package localfs provides the local file-panel backend (localFs.ts parity):
// native path file operations, WSL logical<->native path mapping, and directory watching.
package localfs

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/xxipv6/Dox/internal/procutil"
)

const (
	// WinDrives is the synthetic "This PC" sentinel used by the file panel.
	WinDrives = "drives://"
	// MaxEditableBytes mirrors MAX_EDITABLE_BYTES (2MB).
	MaxEditableBytes = 2 * 1024 * 1024
)

type FileEntry struct {
	Name      string `json:"name"`
	Path      string `json:"path"`
	IsDir     bool   `json:"isDir"`
	IsSymlink bool   `json:"isSymlink"`
	Size      int64  `json:"size"`
	Mtime     int64  `json:"mtime"`
}

type FileStat struct {
	IsDir bool  `json:"isDir"`
	Mtime int64 `json:"mtime"`
	Size  int64 `json:"size"`
}

type RemoteFileContent struct {
	Path    string `json:"path"`
	Content string `json:"content"`
	Size    int64  `json:"size"`
	Mtime   int64  `json:"mtime"`
	Binary  bool   `json:"binary"`
}

type DiskUsageInfo struct {
	Total int64  `json:"total"`
	Used  int64  `json:"used"`
	Avail int64  `json:"avail"`
	Mount string `json:"mount,omitempty"`
}

type ArchiveTarget struct {
	Path string `json:"path"`
}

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

func mtimeSec(t time.Time) int64 { return t.Unix() }

// List reads a directory (native path). Symlinks are reported via lstat.
func List(dir string) ([]FileEntry, error) {
	if runtime.GOOS == "windows" && dir == WinDrives {
		return listDrives(), nil
	}
	dirents, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := make([]FileEntry, 0, len(dirents))
	for _, d := range dirents {
		p := filepath.Join(dir, d.Name())
		var size int64
		var mtime int64
		if st, err := os.Lstat(p); err == nil {
			size = st.Size()
			mtime = mtimeSec(st.ModTime())
		}
		isDir := d.IsDir()
		isLink := d.Type()&os.ModeSymlink != 0
		out = append(out, FileEntry{
			Name:      d.Name(),
			Path:      p,
			IsDir:     isDir,
			IsSymlink: isLink,
			Size:      size,
			Mtime:     mtime,
		})
	}
	SortEntries(out)
	return out, nil
}

// SortEntries orders directories first, then by name case-insensitively.
func SortEntries(entries []FileEntry) {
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

func listDrives() []FileEntry {
	out := []FileEntry{}
	for c := byte('C'); c <= 'Z'; c++ {
		letter := string(rune(c))
		root := letter + `:\`
		if _, err := os.Stat(root); err == nil {
			out = append(out, FileEntry{Name: letter + ":", Path: root, IsDir: true})
		}
	}
	return out
}

// Realpath resolves "." to the user home and otherwise resolves the absolute path.
func Realpath(p string) (string, error) {
	if p == "." {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return home, nil
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", err
	}
	return filepath.Abs(resolved)
}

func Stat(p string) *FileStat {
	st, err := os.Stat(p)
	if err != nil {
		return nil
	}
	return &FileStat{IsDir: st.IsDir(), Mtime: mtimeSec(st.ModTime()), Size: st.Size()}
}

// SanitizeWinName mirrors src/main/fsSafe.ts.
func SanitizeWinName(name string) string {
	if runtime.GOOS != "windows" {
		return name
	}
	illegal := `<>:"/\|?*`
	var b strings.Builder
	for _, r := range name {
		if r < 0x20 || strings.ContainsRune(illegal, r) {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	s := strings.TrimRight(b.String(), ". ")
	lower := strings.ToLower(s)
	reserved := map[string]bool{"con": true, "prn": true, "aux": true, "nul": true,
		"com1": true, "com2": true, "com3": true, "com4": true, "com5": true,
		"com6": true, "com7": true, "com8": true, "com9": true,
		"lpt1": true, "lpt2": true, "lpt3": true, "lpt4": true, "lpt5": true,
		"lpt6": true, "lpt7": true, "lpt8": true, "lpt9": true}
	if reserved[lower] {
		s = "_" + s
	}
	if s == "" {
		s = "_"
	}
	return s
}

func Mkdir(p string, enforceWinName bool) error {
	if runtime.GOOS == "windows" && enforceWinName {
		name := filepath.Base(p)
		if SanitizeWinName(name) != name {
			return fmt.Errorf("Windows 不允许的名字：%s", name)
		}
	}
	return os.Mkdir(p, 0o755)
}

func Rename(from, to string) error { return os.Rename(from, to) }

// ReadText reads a text file for the built-in editor. Binary detection scans the whole buffer.
func ReadText(p string) (RemoteFileContent, error) {
	st, err := os.Stat(p)
	if err != nil {
		return RemoteFileContent{}, err
	}
	if st.Size() > MaxEditableBytes {
		return RemoteFileContent{}, fmt.Errorf(
			"文件 %s 超过 %s 上限，无法在内置编辑器中打开。请用系统编辑器查看。",
			formatSize(st.Size()), formatSize(MaxEditableBytes))
	}
	buf, err := os.ReadFile(p)
	if err != nil {
		return RemoteFileContent{}, err
	}
	binary := bytes.IndexByte(buf, 0) >= 0
	content := ""
	if !binary {
		if utf8.Valid(buf) {
			content = string(buf)
		} else {
			content = strings.ToValidUTF8(string(buf), "�")
		}
	}
	return RemoteFileContent{
		Path:    p,
		Content: content,
		Size:    st.Size(),
		Mtime:   mtimeSec(st.ModTime()),
		Binary:  binary,
	}, nil
}

// WriteText writes content with optional mtime optimistic locking and returns the new mtime.
func WriteText(p, content string, expectedMtime *int64) (int64, error) {
	if expectedMtime != nil {
		if st, err := os.Stat(p); err == nil {
			if mtimeSec(st.ModTime()) != *expectedMtime {
				return 0, errors.New("该文件在你编辑期间已被外部修改。请关闭后重新打开确认最新内容，避免覆盖掉别人的改动。")
			}
		}
	}
	perm := os.FileMode(0o644)
	if st, err := os.Stat(p); err == nil {
		perm = st.Mode().Perm()
	}
	if err := os.WriteFile(p, []byte(content), perm); err != nil {
		return 0, err
	}
	st, err := os.Stat(p)
	if err != nil {
		return 0, err
	}
	return mtimeSec(st.ModTime()), nil
}

// Remove deletes a file (unlink) or a directory tree (symlinks are never followed).
func Remove(p string, isDir bool) error {
	if !isDir {
		return os.Remove(p)
	}
	return os.RemoveAll(p)
}

func archiveBaseName(names []string) string {
	if len(names) == 1 {
		return names[0] + ".tar.gz"
	}
	return fmt.Sprintf("打包-%d项.tar.gz", len(names))
}

func withSuffix(name string, n int) string {
	if n < 2 {
		return name
	}
	return strings.TrimSuffix(name, ".tar.gz") + fmt.Sprintf("-%d.tar.gz", n)
}

// Archive creates a .tar.gz next to the selected items using the system tar.
func Archive(paths []string) (string, error) {
	if len(paths) == 0 {
		return "", errors.New("没有选中任何项")
	}
	parent := filepath.Dir(paths[0])
	names := make([]string, 0, len(paths))
	for _, p := range paths {
		if filepath.Dir(p) != parent {
			return "", errors.New("只能打包同一目录下的项")
		}
		names = append(names, filepath.Base(p))
	}
	base := archiveBaseName(names)
	target := base
	for n := 2; ; n++ {
		if _, err := os.Lstat(filepath.Join(parent, target)); err != nil {
			break
		}
		target = withSuffix(base, n)
	}
	args := append([]string{"-czf", target, "--"}, names...)
	cmd := exec.Command("tar", args...)
	procutil.HideWindow(cmd)
	cmd.Dir = parent
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return "", errors.New("系统里没有 tar 命令，无法打包")
		}
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("打包失败: %s", msg)
		}
		return "", err
	}
	return filepath.Join(parent, target), nil
}

// CopyWithin copies sources into destDir (same session paste), preserving symlinks
// and merging directories without following symlinks (local equivalent of cp -a).
func CopyWithin(sources []string, destDir string) error {
	for _, src := range sources {
		st, err := os.Lstat(src)
		if err != nil {
			return err
		}
		dst := filepath.Join(destDir, filepath.Base(src))
		if src == dst {
			continue
		}
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(src)
			if err != nil {
				return err
			}
			_ = os.Remove(dst)
			if err := os.Symlink(target, dst); err != nil {
				return err
			}
			continue
		}
		if st.IsDir() {
			if err := copyDirMerge(src, dst); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(src, dst, st.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func copyDirMerge(src, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		s := filepath.Join(src, entry.Name())
		d := filepath.Join(dst, entry.Name())
		st, err := os.Lstat(s)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(s)
			if err != nil {
				return err
			}
			_ = os.Remove(d)
			if err := os.Symlink(target, d); err != nil {
				return err
			}
			continue
		}
		if st.IsDir() {
			if err := copyDirMerge(s, d); err != nil {
				return err
			}
			continue
		}
		if err := copyFile(s, d, st.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// ReadFullLimited reads up to max bytes and errors if exceeded (helper for transfers).
func ReadFullLimited(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("超过 %d 字节上限", max)
	}
	return data, nil
}
