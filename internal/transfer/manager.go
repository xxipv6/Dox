// Package transfer implements Dox's local/remote file transfer queue:
// local copy, SFTP upload/download, tar-stream directory transfer and
// server-to-server relay. Progress is pushed through a single update callback.
package transfer

import (
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const (
	StatusPending  = "pending"
	StatusActive   = "active"
	StatusDone     = "done"
	StatusError    = "error"
	StatusCanceled = "canceled"

	DirUpload   = "upload"
	DirDownload = "download"

	maxConcurrent      = 8
	emitInterval       = 100 * time.Millisecond
	maxFinishedTasks   = 500
	autoDismiss        = 3000 * time.Millisecond
	errCanceledMessage = "传输已取消"
)

var errCanceled = errors.New(errCanceledMessage)

// Task is the public snapshot shape consumed by the renderer (TransferTask).
type Task struct {
	ID            string `json:"id"`
	SessionID     string `json:"sessionId"`
	ContainerName string `json:"containerName,omitempty"`
	Direction     string `json:"direction"`
	LocalPath     string `json:"localPath"`
	RemotePath    string `json:"remotePath"`
	FileName      string `json:"fileName"`
	Size          int64  `json:"size"`
	Transferred   int64  `json:"transferred"`
	Status        string `json:"status"`
	Error         string `json:"error,omitempty"`
}

// ContainerIO is implemented by the agent-backed container file helper.
// Stage operations use the host /tmp relay (docker cp) while direct streams
// go through the dox-agent NDJSON channel.
type ContainerIO interface {
	Stat(container, p string) (isDir bool, size int64, err error)
	List(container, dir string) ([]ContainerDirEntry, error)
	MkdirAll(container, dir string) error
	Cp(from, to string) error
	StreamUpload(localPath, containerPath string, progress func(int64), canceled func() bool) error
	StreamDownload(containerPath, localPath string, progress func(int64), canceled func() bool, setCancel func(func())) error
}

type ContainerDirEntry struct {
	Name      string `json:"name"`
	IsDir     bool   `json:"isDir"`
	IsSymlink bool   `json:"isSymlink"`
	Size      int64  `json:"size"`
}

// Options holds the bridge callbacks the manager relies on.
type Options struct {
	Emit          func([]Task)
	GetSFTP       func(sessionID string) (*sftp.Client, error)
	GetClient     func(sessionID string) *ssh.Client
	GetContainer  func(sessionID, container string) (ContainerIO, error)
	IsLocal       func(sessionID string) bool
	IsWsl         func(sessionID string) bool
	ToNative      func(sessionID, logical string) (string, error)
	LogicalJoin   func(sessionID string, elem ...string) string
	P2PTarget     func(sessionID string) *P2PTarget
	HomeDirectory func() string
}

type P2PTarget struct {
	Host     string
	Port     int
	Username string
}

type entry struct {
	Task
	run             func(e *entry) error
	cancelFn        func()
	cancelRequested atomic.Bool
	finished        bool
}

type Manager struct {
	opts Options

	mu      sync.Mutex
	entries map[string]*entry
	order   []string
	queue   []string
	active  int
	gen     int64
	timers  map[string]*time.Timer

	emitMu        sync.Mutex
	lastEmitAt    time.Time
	emitScheduled bool

	tarMu      sync.Mutex
	tarSupport map[string]bool
	machineMu  sync.Mutex
	machineIDs map[string]string
	p2pLocks   sync.Map // sessionID -> *sync.Mutex
	closed     atomic.Bool
}

func NewManager(opts Options) *Manager {
	return &Manager{
		opts:       opts,
		entries:    make(map[string]*entry),
		timers:     make(map[string]*time.Timer),
		tarSupport: make(map[string]bool),
		machineIDs: make(map[string]string),
	}
}

func (m *Manager) List() []Task {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Task, 0, len(m.order))
	for _, id := range m.order {
		if e, ok := m.entries[id]; ok {
			out = append(out, e.Task)
		}
	}
	if out == nil {
		out = []Task{}
	}
	return out
}

func (m *Manager) emit() {
	if m.opts.Emit == nil {
		return
	}
	m.opts.Emit(m.List())
}

func (m *Manager) emitThrottled() {
	m.emitMu.Lock()
	now := time.Now()
	should := now.Sub(m.lastEmitAt) >= emitInterval
	if should {
		m.lastEmitAt = now
	}
	m.emitMu.Unlock()
	if should {
		m.emit()
	}
}

func (m *Manager) scheduleEmit() {
	if m.opts.Emit == nil {
		return
	}
	m.emitMu.Lock()
	if m.emitScheduled {
		m.emitMu.Unlock()
		return
	}
	m.emitScheduled = true
	m.emitMu.Unlock()
	go func() {
		time.Sleep(2 * time.Millisecond)
		m.emitMu.Lock()
		m.emitScheduled = false
		m.emitMu.Unlock()
		m.emit()
	}()
}

func (m *Manager) createTask(sessionID, direction, localPath, remotePath string, size int64, displayName, containerName string) *entry {
	e := &entry{Task: Task{
		ID:            uuid.NewString(),
		SessionID:     sessionID,
		ContainerName: containerName,
		Direction:     direction,
		LocalPath:     localPath,
		RemotePath:    remotePath,
		FileName:      displayName,
		Size:          size,
		Status:        StatusPending,
	}}
	if e.FileName == "" {
		if direction == DirUpload {
			e.FileName = filepath.Base(localPath)
		} else {
			e.FileName = path.Base(remotePath)
		}
	}
	m.mu.Lock()
	m.entries[e.ID] = e
	m.order = append(m.order, e.ID)
	m.pruneFinishedLocked()
	m.mu.Unlock()
	return e
}

func (m *Manager) pruneFinishedLocked() {
	finished := 0
	for _, e := range m.entries {
		if e.Status == StatusDone || e.Status == StatusError || e.Status == StatusCanceled {
			finished++
		}
	}
	excess := finished - maxFinishedTasks
	if excess <= 0 {
		return
	}
	for _, id := range m.order {
		if excess <= 0 {
			break
		}
		e := m.entries[id]
		if e == nil {
			continue
		}
		if e.Status == StatusDone || e.Status == StatusError || e.Status == StatusCanceled {
			m.removeLocked(id)
			excess--
		}
	}
}

func (m *Manager) removeLocked(id string) {
	if t := m.timers[id]; t != nil {
		t.Stop()
		delete(m.timers, id)
	}
	delete(m.entries, id)
	for i, oid := range m.order {
		if oid == id {
			m.order = append(m.order[:i], m.order[i+1:]...)
			break
		}
	}
}

func (m *Manager) settle(e *entry, status string) {
	m.mu.Lock()
	e.Status = status
	e.finished = true
	if status == StatusError {
		m.mu.Unlock()
		return
	}
	id := e.ID
	m.timers[id] = time.AfterFunc(autoDismiss, func() {
		m.mu.Lock()
		delete(m.timers, id)
		if cur, ok := m.entries[id]; ok && (cur.Status == StatusDone || cur.Status == StatusCanceled) {
			m.removeLocked(id)
		}
		m.mu.Unlock()
		m.emit()
	})
	m.mu.Unlock()
}

func (m *Manager) push(e *entry) {
	m.mu.Lock()
	m.queue = append(m.queue, e.ID)
	m.mu.Unlock()
	m.scheduleEmit()
	m.pump()
}

func (m *Manager) pump() {
	for {
		m.mu.Lock()
		if m.active >= maxConcurrent || len(m.queue) == 0 {
			m.mu.Unlock()
			return
		}
		id := m.queue[0]
		m.queue = m.queue[1:]
		e := m.entries[id]
		if e == nil || e.Status != StatusPending {
			m.mu.Unlock()
			continue
		}
		m.active++
		m.mu.Unlock()
		go func(e *entry) {
			m.runEntry(e)
			m.mu.Lock()
			m.active--
			m.mu.Unlock()
			m.emit()
			m.pump()
		}(e)
	}
}

func (m *Manager) runEntry(e *entry) {
	m.mu.Lock()
	e.Status = StatusActive
	m.mu.Unlock()
	m.emit()
	err := e.run(e)
	if err == nil && e.cancelRequested.Load() {
		err = errCanceled
	}
	if err == nil {
		m.mu.Lock()
		if e.Size > 0 {
			e.Transferred = e.Size
		} else {
			e.Size = e.Transferred
		}
		m.mu.Unlock()
		m.settle(e, StatusDone)
		return
	}
	if errors.Is(err, errCanceled) || e.cancelRequested.Load() {
		m.settle(e, StatusCanceled)
		return
	}
	m.mu.Lock()
	e.Error = err.Error()
	m.mu.Unlock()
	m.settle(e, StatusError)
}

func (m *Manager) Cancel(id string) {
	m.mu.Lock()
	e := m.entries[id]
	if e == nil || e.finished {
		m.mu.Unlock()
		return
	}
	if e.Status == StatusPending {
		m.mu.Unlock()
		m.settle(e, StatusCanceled)
		m.emit()
		return
	}
	e.cancelRequested.Store(true)
	fn := e.cancelFn
	m.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (m *Manager) ClearFinished() {
	m.mu.Lock()
	for _, id := range append([]string(nil), m.order...) {
		e := m.entries[id]
		if e != nil && (e.Status == StatusDone || e.Status == StatusError || e.Status == StatusCanceled) {
			m.removeLocked(id)
		}
	}
	m.mu.Unlock()
	m.emit()
}

func (m *Manager) CancelAll() {
	m.mu.Lock()
	m.gen++
	var canceledPending []string
	for _, e := range m.entries {
		if e.Status == StatusPending {
			e.Status = StatusCanceled
			e.finished = true
			canceledPending = append(canceledPending, e.ID)
		} else if e.Status == StatusActive {
			e.cancelRequested.Store(true)
			if e.cancelFn != nil {
				e.cancelFn()
			}
		}
	}
	filtered := m.queue[:0]
	for _, id := range m.queue {
		if e := m.entries[id]; e != nil && e.Status == StatusPending {
			filtered = append(filtered, id)
		}
	}
	m.queue = filtered
	if len(canceledPending) > 0 {
		time.AfterFunc(autoDismiss, func() {
			m.mu.Lock()
			for _, id := range canceledPending {
				if e := m.entries[id]; e != nil && e.Status == StatusCanceled {
					m.removeLocked(id)
				}
			}
			m.mu.Unlock()
			m.emit()
		})
	}
	m.mu.Unlock()
	m.emit()
}

func (m *Manager) Close() {
	m.closed.Store(true)
	m.CancelAll()
}

// --- shared helpers ---

func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func firstLine(s string) string {
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		if l != "" {
			return l
		}
	}
	return ""
}

func toPosixRel(rel string) string {
	return strings.ReplaceAll(rel, string(filepath.Separator), "/")
}

func sanitizeWinName(name string) string {
	if runtime.GOOS != "windows" {
		return name
	}
	// Mirrors fsSafe.sanitizeWinName: invalid Windows chars including control
	// bytes, trailing dots/spaces, and reserved device names.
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
		return "_"
	}
	reserved := []string{"CON", "PRN", "AUX", "NUL", "COM1", "COM2", "COM3", "COM4", "COM5", "COM6", "COM7", "COM8", "COM9", "LPT1", "LPT2", "LPT3", "LPT4", "LPT5", "LPT6", "LPT7", "LPT8", "LPT9"}
	upper := strings.ToUpper(strings.Split(out, ".")[0])
	for _, r := range reserved {
		if upper == r {
			return "_" + out
		}
	}
	return out
}

func bumpCopyName(dir, name string) string {
	if _, err := os.Lstat(filepath.Join(dir, name)); err != nil {
		return name
	}
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	if stem == "" {
		stem = name
		ext = ""
	}
	for n := 2; ; n++ {
		cand := fmt.Sprintf("%s-%d%s", stem, n, ext)
		if _, err := os.Lstat(filepath.Join(dir, cand)); err != nil {
			return cand
		}
	}
}

// sortedKeys is used for deterministic group ordering in server copy.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// CustomRunner drives a task whose data path is supplied by the bridge
// (container transfers, agent streams). progress updates transferred bytes,
// setCancel registers a cancel callback, isCanceled reports user cancel.
type CustomRunner func(progress func(int64), setCancel func(func()), isCanceled func() bool) error

// EnqueueCustom adds a task executed by runner and pushes it to the queue.
func (m *Manager) EnqueueCustom(sessionID, containerName, direction, localPath, remotePath, fileName string, size int64, runner CustomRunner) Task {
	e := m.createTask(sessionID, direction, localPath, remotePath, size, fileName, containerName)
	e.run = func(e *entry) error {
		return runner(func(n int64) {
			m.mu.Lock()
			e.Transferred = n
			m.mu.Unlock()
			m.emitThrottled()
		}, func(fn func()) {
			m.mu.Lock()
			e.cancelFn = fn
			requested := e.cancelRequested.Load()
			m.mu.Unlock()
			if requested && fn != nil {
				fn()
			}
		}, e.cancelRequested.Load)
	}
	m.push(e)
	return e.Task
}
