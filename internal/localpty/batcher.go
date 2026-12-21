package localpty

import (
	"sync"
	"time"
)

const (
	flushInterval = 4 * time.Millisecond
	flushBytes    = 64 * 1024
)

// batcher coalesces pty output chunks like src/main/chunkBatcher.ts:
// flush when 4ms elapses or 64KiB accumulates, strictly preserving order.
// send is invoked while holding the lock so concurrent timer/push flushes cannot reorder.
type batcher struct {
	mu     sync.Mutex
	buf    []byte
	timer  *time.Timer
	closed bool
	send   func([]byte)
}

func newBatcher(send func([]byte)) *batcher {
	return &batcher{send: send}
}

func (b *batcher) push(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.buf = append(b.buf, chunk...)
	if len(b.buf) >= flushBytes {
		b.flushLocked()
		return
	}
	if b.timer == nil {
		b.timer = time.AfterFunc(flushInterval, b.flush)
	}
}

func (b *batcher) flush() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flushLocked()
}

func (b *batcher) flushLocked() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if len(b.buf) == 0 {
		return
	}
	data := b.buf
	b.buf = nil
	b.send(data)
}

func (b *batcher) dispose() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	b.buf = nil
	b.closed = true
}
