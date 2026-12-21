package localfs

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/fsnotify/fsnotify"
)

// WatchEvent is the payload broadcast on agent:fsEvent for local panels.
type WatchEvent struct {
	SessionID string
	Dirs      []string
}

type watchGroup struct {
	watcher   *fsnotify.Watcher
	dirs      map[string]bool
	dirty     map[string]bool
	timer     *time.Timer
	done      chan struct{}
	closeOnce sync.Once
}

// Watcher watches local directories per session and coalesces changes every 300ms.
// Each session owns one fsnotify watcher; Set replaces its watched dir set (idempotent).
type Watcher struct {
	resolver *Resolver
	emit     func(sessionID string, event WatchEvent)

	mu     sync.Mutex
	groups map[string]*watchGroup
	closed bool
}

// NewWatcher creates a local directory watcher. emit receives (sessionId, event).
func NewWatcher(resolver *Resolver, emit func(sessionID string, event WatchEvent)) *Watcher {
	return &Watcher{resolver: resolver, emit: emit, groups: map[string]*watchGroup{}}
}

// SetDirs replaces the watched directory set for sessionID. Empty dirs unwatch the session.
func (w *Watcher) SetDirs(sessionID string, dirs []string) {
	keep := map[string]bool{}
	for _, d := range dirs {
		if d == "" {
			continue
		}
		keep[d] = true
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	if len(keep) == 0 {
		g := w.groups[sessionID]
		delete(w.groups, sessionID)
		w.mu.Unlock()
		closeGroup(g)
		return
	}
	g := w.groups[sessionID]
	if g == nil {
		fsw, err := fsnotify.NewWatcher()
		if err != nil {
			w.mu.Unlock()
			return
		}
		g = &watchGroup{watcher: fsw, dirs: map[string]bool{}, dirty: map[string]bool{}, done: make(chan struct{})}
		w.groups[sessionID] = g
		go w.loop(sessionID, g)
	}
	// reconcile added/removed dirs
	for dir := range g.dirs {
		if !keep[dir] {
			delete(g.dirs, dir)
			_ = g.watcher.Remove(w.toNative(sessionID, dir))
		}
	}
	for dir := range keep {
		if g.dirs[dir] {
			continue
		}
		if err := g.watcher.Add(w.toNative(sessionID, dir)); err == nil {
			g.dirs[dir] = true
		}
	}
	w.mu.Unlock()
}

// Unwatch stops all watches for sessionID.
func (w *Watcher) Unwatch(sessionID string) { w.SetDirs(sessionID, nil) }

// Reset drops all watch groups (used when the renderer reloads).
func (w *Watcher) Reset() {
	w.mu.Lock()
	groups := w.groups
	w.groups = map[string]*watchGroup{}
	w.mu.Unlock()
	for _, g := range groups {
		closeGroup(g)
	}
}

// Close stops all watchers.
func (w *Watcher) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	groups := w.groups
	w.groups = map[string]*watchGroup{}
	w.mu.Unlock()
	for _, g := range groups {
		closeGroup(g)
	}
}

func closeGroup(g *watchGroup) {
	if g == nil {
		return
	}
	g.closeOnce.Do(func() {
		close(g.done)
		_ = g.watcher.Close()
	})
}

func (w *Watcher) toNative(sessionID, logical string) string {
	if w.resolver != nil {
		return w.resolver.ToNative(sessionID, logical)
	}
	return logical
}

func (w *Watcher) logicalForNative(g *watchGroup, sessionID, native string) string {
	// Prefer the logical dir whose native form matches the changed path.
	for dir := range g.dirs {
		nativeDir := w.toNative(sessionID, dir)
		if rimEqual(nativeDir, native) || isUnder(native, nativeDir) {
			return dir
		}
	}
	return ""
}

func rimEqual(a, b string) bool {
	// Windows paths are case-insensitive; filepath.Clean them first.
	return filepath.Clean(a) == filepath.Clean(b)
}

func isUnder(child, parent string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	if len(rel) == 0 || rel == "." {
		return true
	}
	return !(len(rel) >= 2 && rel[0] == '.' && rel[1] == '.')
}

func (w *Watcher) loop(sessionID string, g *watchGroup) {
	defer closeGroup(g)
	for {
		select {
		case <-g.done:
			return
		case ev, ok := <-g.watcher.Events:
			if !ok {
				return
			}
			if ev.Op == fsnotify.Chmod {
				continue
			}
			w.mu.Lock()
			cur := w.groups[sessionID]
			if cur != g {
				w.mu.Unlock()
				return
			}
			logical := ""
			eventDir := filepath.Dir(ev.Name)
			if g.dirs[logical] {
				_ = eventDir
			}
			// Find matching logical dir by native path; also handle dir removal itself.
			for dir := range g.dirs {
				nativeDir := w.toNative(sessionID, dir)
				if rimEqual(nativeDir, eventDir) || rimEqual(nativeDir, ev.Name) || isUnder(ev.Name, nativeDir) {
					logical = dir
					break
				}
			}
			if ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
				// Watched directory removed: if the event is the dir itself, drop the watch.
				for dir := range g.dirs {
					if rimEqual(w.toNative(sessionID, dir), ev.Name) {
						delete(g.dirs, dir)
					}
				}
			}
			if logical == "" {
				w.mu.Unlock()
				continue
			}
			g.dirty[logical] = true
			if g.timer == nil {
				g.timer = time.AfterFunc(300*time.Millisecond, func() {
					w.mu.Lock()
					var dirs []string
					for d := range g.dirty {
						dirs = append(dirs, d)
					}
					g.dirty = map[string]bool{}
					g.timer = nil
					w.mu.Unlock()
					if len(dirs) > 0 && w.emit != nil {
						w.emit(sessionID, WatchEvent{SessionID: sessionID, Dirs: dirs})
					}
				})
			}
			w.mu.Unlock()
		case err, ok := <-g.watcher.Errors:
			if !ok || err != nil {
				// Errors are non-fatal for the panel; keep watching other dirs.
				continue
			}
		}
	}
}
