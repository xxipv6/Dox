package sshsvc

import (
	"io"
	"sync"
	"time"
)

const (
	flushInterval = 4 * time.Millisecond
	flushBytes    = 64 * 1024
)

type batcher struct {
	mu     sync.Mutex
	buf    []byte
	timer  *time.Timer
	closed bool
	send   func([]byte)
}

func newBatcher(send func([]byte)) *batcher { return &batcher{send: send} }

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

func pumpReader(r io.Reader, b *batcher) {
	buf := make([]byte, flushBytes)
	for {
		n, err := r.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			b.push(chunk)
		}
		if err != nil {
			return
		}
	}
}
