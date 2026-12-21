package localfs

import (
	"errors"
	"path"
	"path/filepath"
	"strings"
)

var errNotWSL = errors.New("该会话不是 WSL，无法查询 WSL home")

func assertDistro(distro string) error {
	if distro == "" || distro != strings.TrimSpace(distro) || strings.ContainsAny(distro, "/\\\x00") {
		return errors.New("无效的 WSL 发行版名称：" + distro)
	}
	for _, r := range distro {
		if r < 0x20 || r == 0x7f {
			return errors.New("无效的 WSL 发行版名称：" + distro)
		}
	}
	return nil
}

// NormalizeWslPosixPath validates a logical WSL POSIX absolute path.
func normalizeWslPosixPath(p string) (string, error) {
	if !strings.HasPrefix(p, "/") || strings.ContainsRune(p, 0) || strings.ContainsRune(p, '\\') || IsWinPath(p) || strings.HasPrefix(p, "drives://") {
		return "", errors.New("不是有效的 WSL POSIX 绝对路径：" + p)
	}
	return path.Clean(p), nil
}

func wslUncRoot(distro string) (string, error) {
	if err := assertDistro(distro); err != nil {
		return "", err
	}
	return `\\wsl.localhost\` + distro + `\`, nil
}

// ToWslUncPath converts a logical POSIX path to the wsl.localhost UNC path.
func ToWslUncPath(distro, logical string) (string, error) {
	normalized, err := normalizeWslPosixPath(logical)
	if err != nil {
		return "", err
	}
	root, err := wslUncRoot(distro)
	if err != nil {
		return "", err
	}
	if normalized == "/" {
		return root, nil
	}
	return root + strings.ReplaceAll(normalized[1:], "/", `\`), nil
}

// WslWindowsMountToNative maps /mnt/<drive>[/rest] to a host drive path.
func WslWindowsMountToNative(logical string) (string, bool) {
	normalized, err := normalizeWslPosixPath(logical)
	if err != nil {
		return "", false
	}
	if !strings.HasPrefix(normalized, "/mnt/") {
		return "", false
	}
	rest := normalized[len("/mnt/"):]
	if rest == "" {
		return "", false
	}
	seg := rest
	tail := ""
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		seg = rest[:i]
		tail = rest[i+1:]
	}
	if len(seg) != 1 || seg[0] < 'a' || seg[0] > 'z' {
		return "", false
	}
	drive := strings.ToUpper(seg) + `:\`
	if tail == "" {
		return drive, true
	}
	return drive + strings.ReplaceAll(tail, "/", `\`), true
}

// WslWindowsMountFromNative maps a host drive path back to /mnt/<drive>.
func WslWindowsMountFromNative(native string) (string, bool) {
	if native == "" || strings.ContainsRune(native, 0) {
		return "", false
	}
	value := native
	if len(value) >= 6 && strings.EqualFold(value[:4], `\\?\`) && IsWinPath(value[4:]) {
		value = value[4:]
	}
	if !IsWinPath(value) {
		return "", false
	}
	// Normalize slashes on non-Windows hosts too.
	value = strings.ReplaceAll(value, "/", `\`)
	drive := strings.ToLower(string(value[0]))
	rest := strings.TrimLeft(value[2:], `\`)
	if rest == "" {
		return "/mnt/" + drive, true
	}
	logical := "/mnt/" + drive + "/" + strings.ReplaceAll(rest, `\`, "/")
	normalized, err := normalizeWslPosixPath(logical)
	if err != nil {
		return "", false
	}
	return normalized, true
}

// ToWslNativePath maps a logical WSL path to the actual host path.
func ToWslNativePath(distro, logical string) (string, error) {
	if err := assertDistro(distro); err != nil {
		return "", err
	}
	if native, ok := WslWindowsMountToNative(logical); ok {
		return native, nil
	}
	unc, err := ToWslUncPath(distro, logical)
	if err != nil {
		return "", err
	}
	// Node win32.normalize keeps trailing backslash on root; filepath on Windows cleans it.
	if unc == `\\wsl.localhost\`+distro+`\` {
		return unc, nil
	}
	return filepath.Clean(unc), nil
}

// FromWslUncPath converts a wsl.localhost / wsl$ UNC path of distro back to POSIX.
func FromWslUncPath(distro, native string) (string, error) {
	if err := assertDistro(distro); err != nil {
		return "", err
	}
	if native == "" || strings.ContainsRune(native, 0) {
		return "", errors.New("无效的 WSL UNC 路径")
	}
	value := native
	if len(value) >= 8 && strings.EqualFold(value[:8], `\\?\UNC\`) {
		value = `\\` + value[8:]
	}
	value = strings.ReplaceAll(value, "/", `\`)
	roots := []string{`\\wsl.localhost\` + distro, `\\wsl$\` + distro}
	var root string
	for _, candidate := range roots {
		if len(value) >= len(candidate) && strings.EqualFold(value[:len(candidate)], candidate) &&
			(len(value) == len(candidate) || value[len(candidate)] == '\\') {
			root = candidate
			break
		}
	}
	if root == "" {
		return "", errors.New("路径不属于 WSL 发行版 " + distro + "：" + native)
	}
	rest := strings.TrimLeft(value[len(root):], `\`)
	if rest == "" {
		return "/", nil
	}
	return normalizeWslPosixPath("/" + strings.ReplaceAll(rest, `\`, "/"))
}

// FromWslNativePath maps a host path back to the renderer's logical POSIX path.
func FromWslNativePath(distro, native string) (string, error) {
	if err := assertDistro(distro); err != nil {
		return "", err
	}
	if logical, ok := WslWindowsMountFromNative(native); ok {
		return logical, nil
	}
	return FromWslUncPath(distro, native)
}
