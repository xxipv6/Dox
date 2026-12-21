package localfs

import (
	"runtime"
	"sync"
)

// DiskUsage reports filesystem space for p. Returns nil when unavailable.
func DiskUsage(p string) *DiskUsageInfo {
	return diskUsageOS(p)
}

// IsWinPath mirrors shared/localPath.ts isWinPath.
func IsWinPath(p string) bool {
	if len(p) < 3 {
		return false
	}
	c := p[0]
	letter := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
	return letter && p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

// WSLDistroProvider reports the WSL distro for a local session id.
type WSLDistroProvider func(sessionId string) string

// Resolver maps logical (renderer) paths to native filesystem paths for WSL sessions.
// Non-WSL sessions pass paths through unchanged.
type Resolver struct {
	distroOf WSLDistroProvider
	homeOf   func(distro string) (string, error)

	mu    sync.Mutex
	cache map[string]string
}

// NewResolver builds a resolver; homeOf defaults to querying wsl.exe.
func NewResolver(distroOf WSLDistroProvider, homeOf func(string) (string, error)) *Resolver {
	if homeOf == nil {
		homeOf = queryWslHome
	}
	return &Resolver{distroOf: distroOf, homeOf: homeOf, cache: map[string]string{}}
}

func (r *Resolver) Distro(sessionId string) string {
	if r == nil || r.distroOf == nil {
		return ""
	}
	return r.distroOf(sessionId)
}

func (r *Resolver) IsWSL(sessionId string) bool { return r.Distro(sessionId) != "" }

func (r *Resolver) ToNative(sessionId, logical string) string {
	distro := r.Distro(sessionId)
	if distro == "" {
		return logical
	}
	native, err := ToWslNativePath(distro, logical)
	if err != nil {
		return logical
	}
	return native
}

func (r *Resolver) FromNative(sessionId, native string) string {
	distro := r.Distro(sessionId)
	if distro == "" {
		return native
	}
	logical, err := FromWslNativePath(distro, native)
	if err != nil {
		return native
	}
	return logical
}

// WSLHome returns the cached logical WSL home for the session's distro.
func (r *Resolver) WSLHome(sessionId string) (string, error) {
	distro := r.Distro(sessionId)
	if distro == "" {
		return "", errNotWSL
	}
	if err := assertDistro(distro); err != nil {
		return "", err
	}
	r.mu.Lock()
	if home, ok := r.cache[distro]; ok {
		r.mu.Unlock()
		return home, nil
	}
	r.mu.Unlock()
	home, err := r.homeOf(distro)
	if err != nil {
		home = "/"
	}
	normalized, err := normalizeWslPosixPath(home)
	if err != nil {
		normalized = "/"
	}
	r.mu.Lock()
	r.cache[distro] = normalized
	r.mu.Unlock()
	return normalized, nil
}

var _ = runtime.GOOS
