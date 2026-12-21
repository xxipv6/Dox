package desktop

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// ---- agent archive event hub ----

type archiveStreamSub struct {
	key string
	ch  chan map[string]any
}

type archiveHub struct {
	b       *DoxBridge
	mu      sync.Mutex
	streams map[string]*archiveStreamSub
}

func newArchiveHub(b *DoxBridge) *archiveHub {
	return &archiveHub{b: b, streams: map[string]*archiveStreamSub{}}
}

func (h *archiveHub) dispatch(targetKey string, ev map[string]any) {
	if closed, _ := ev["closed"].(bool); closed {
		h.mu.Lock()
		var chs []chan map[string]any
		for _, s := range h.streams {
			if s.key == targetKey {
				chs = append(chs, s.ch)
			}
		}
		h.mu.Unlock()
		for _, ch := range chs {
			select {
			case ch <- map[string]any{"type": "done", "error": "助手通道已关闭"}:
			default:
			}
		}
		return
	}
	id, _ := ev["id"].(string)
	if id == "" {
		return
	}
	h.mu.Lock()
	sub := h.streams[id]
	h.mu.Unlock()
	if sub == nil {
		return
	}
	select {
	case sub.ch <- ev:
	default:
		// Bounded buffer should be enough for the agent's credit window; if the
		// consumer is stalled, wake it with an error instead of blocking the
		// agent read loop.
		select {
		case sub.ch <- map[string]any{"type": "done", "error": "归档事件队列溢出"}:
		default:
		}
	}
}

func (h *archiveHub) register(sessionID, containerName, id string) (chan map[string]any, func()) {
	targetKey := sessionID + "\x00" + containerName
	h.mu.Lock()
	// Re-register on every stream: the agent manager clears its handler table
	// on uninstall/channel teardown, so caching by target key would leave the
	// hub deaf after the agent is reinstalled.
	h.b.ag.SetArchiveHandler(sessionID, containerName, func(ev map[string]any) {
		h.dispatch(targetKey, ev)
	})
	sub := &archiveStreamSub{key: targetKey, ch: make(chan map[string]any, 64)}
	h.streams[id] = sub
	h.mu.Unlock()
	return sub.ch, func() {
		h.mu.Lock()
		if h.streams[id] == sub {
			delete(h.streams, id)
		}
		h.mu.Unlock()
	}
}

// ---- local archive entries + ustar/PAX writer ----

type archiveLocalEntry struct {
	AbsPath string
	Name    string // posix relative path, directories end with '/'
	Size    int64
	Mode    uint32
	Mtime   int64
	IsDir   bool
}

const archiveStreamMinVer = "0.9.0"

func collectArchiveEntries(localRoot, rootName string, stale func() bool, entries *[]archiveLocalEntry, fileCount *int, total *int64) error {
	err := filepath.WalkDir(localRoot, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if stale != nil && stale() {
			return filepath.SkipAll
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if !d.IsDir() && !d.Type().IsRegular() {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		rel, rerr := filepath.Rel(localRoot, p)
		if rerr != nil {
			return rerr
		}
		name := rootName
		if rel != "." {
			name = path.Join(rootName, filepath.ToSlash(rel))
		}
		isDir := info.IsDir()
		if isDir {
			name += "/"
		}
		en := archiveLocalEntry{
			AbsPath: p, Name: name, Size: info.Size(),
			Mode: uint32(info.Mode().Perm()), Mtime: info.ModTime().Unix(), IsDir: isDir,
		}
		if isDir {
			en.Size = 0
		}
		*entries = append(*entries, en)
		if !isDir {
			*fileCount++
		}
		*total += archiveEntryBytes(en)
		return nil
	})
	if err == nil {
		*total += archiveTarTrailerSize
	}
	return err
}

const (
	archiveTarBlock       = 512
	archiveMaxOctalSize   = int64(0o77777777777)
	archiveTarTrailerSize = 1024
)

func archivePadSize(size int64) int {
	return int((archiveTarBlock - size%archiveTarBlock) % archiveTarBlock)
}

func archivePaxRecord(key, value string) []byte {
	tail := " " + key + "=" + value + "\n"
	tailLen := len(tail)
	l := tailLen + 1
	for {
		next := len(strconv.Itoa(l)) + tailLen
		if next == l {
			break
		}
		l = next
	}
	return []byte(strconv.Itoa(l) + tail)
}

func archiveSplitUstarName(name string) (prefix, base string, ok bool) {
	if len(name) <= 100 {
		return "", name, true
	}
	parts := strings.Split(name, "/")
	for i := 1; i < len(parts); i++ {
		pre := strings.Join(parts[:i], "/")
		rest := strings.Join(parts[i:], "/")
		if len(pre) <= 155 && len(rest) <= 100 {
			return pre, rest, true
		}
	}
	return "", "", false
}

func archiveWriteOctal(buf []byte, value int64, offset, length int) {
	s := strconv.FormatInt(value, 8)
	if len(s) > length-1 {
		s = s[len(s)-(length-1):]
	}
	for i := 0; i < length-1-len(s); i++ {
		buf[offset+i] = '0'
	}
	copy(buf[offset+length-1-len(s):offset+length-1], s)
	buf[offset+length-1] = 0
}

func archiveWriteString(buf []byte, s string, offset, length int) {
	b := []byte(s)
	if len(b) > length {
		b = b[:length]
	}
	copy(buf[offset:], b)
}

func archiveMakeHeader(name, prefix string, size int64, mode uint32, mtime int64, typeflag byte) []byte {
	buf := make([]byte, archiveTarBlock)
	archiveWriteString(buf, name, 0, 100)
	archiveWriteOctal(buf, int64(mode&0o7777), 100, 8)
	archiveWriteOctal(buf, 0, 108, 8)
	archiveWriteOctal(buf, 0, 116, 8)
	archiveWriteOctal(buf, size, 124, 12)
	if mtime < 0 {
		mtime = 0
	}
	archiveWriteOctal(buf, mtime, 136, 12)
	for i := 148; i < 156; i++ {
		buf[i] = ' '
	}
	buf[156] = typeflag
	copy(buf[257:], "ustar\x00"+"00")
	archiveWriteString(buf, "dox", 265, 32)
	archiveWriteString(buf, "dox", 297, 32)
	archiveWriteOctal(buf, 0, 329, 8)
	archiveWriteOctal(buf, 0, 337, 8)
	archiveWriteString(buf, prefix, 345, 155)
	var sum int64
	for _, b := range buf {
		sum += int64(b)
	}
	chk := fmt.Sprintf("%06o", sum)
	copy(buf[148:154], chk)
	buf[154] = 0
	buf[155] = ' '
	return buf
}

func archiveHeaderBlocks(en archiveLocalEntry) [][]byte {
	splitPrefix, splitName, splitOK := archiveSplitUstarName(en.Name)
	needPaxPath := !splitOK
	needPaxSize := !en.IsDir && en.Size > archiveMaxOctalSize
	var blocks [][]byte
	if needPaxPath || needPaxSize {
		var data []byte
		if needPaxPath {
			data = append(data, archivePaxRecord("path", en.Name)...)
		}
		if needPaxSize {
			data = append(data, archivePaxRecord("size", strconv.FormatInt(en.Size, 10))...)
		}
		blocks = append(blocks, archiveMakeHeader("PaxHeader", "", int64(len(data)), 0o644, en.Mtime, 'x'))
		blocks = append(blocks, data)
		if pad := archivePadSize(int64(len(data))); pad > 0 {
			blocks = append(blocks, make([]byte, pad))
		}
	}
	nameField := splitName
	prefixField := splitPrefix
	if needPaxPath {
		nameField = en.Name
		prefixField = ""
	}
	sizeField := en.Size
	if en.IsDir || needPaxSize {
		sizeField = 0
	}
	tf := byte('0')
	if en.IsDir {
		tf = '5'
	}
	blocks = append(blocks, archiveMakeHeader(nameField, prefixField, sizeField, en.Mode, en.Mtime, tf))
	return blocks
}

func archiveEntryBytes(en archiveLocalEntry) int64 {
	_, _, splitOK := archiveSplitUstarName(en.Name)
	needPaxPath := !splitOK
	needPaxSize := !en.IsDir && en.Size > archiveMaxOctalSize
	var n int64
	if needPaxPath || needPaxSize {
		var paxLen int
		if needPaxPath {
			paxLen += len(archivePaxRecord("path", en.Name))
		}
		if needPaxSize {
			paxLen += len(archivePaxRecord("size", strconv.FormatInt(en.Size, 10)))
		}
		n += archiveTarBlock + int64(paxLen) + int64(archivePadSize(int64(paxLen)))
	}
	n += archiveTarBlock
	if !en.IsDir {
		n += en.Size + int64(archivePadSize(en.Size))
	}
	return n
}

const archiveTarTrailerBytes = "\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00"

// ---- archive upload ----

func (b *DoxBridge) containerArchiveUpload(sessionID, containerName string, entries []archiveLocalEntry, total int64, remoteDir string, progress func(int64), setCancel func(func()), isCanceled func() bool) error {
	call := func(method string, params map[string]any) ([]byte, error) {
		return b.ag.Call(sessionID, containerName, method, params)
	}
	if isCanceled() {
		return errors.New("__transfer_canceled__")
	}
	id := uuidString()
	if _, err := call("fs_extract_begin", map[string]any{"id": id, "path": remoteDir, "size": total}); err != nil {
		return err
	}
	var mu sync.Mutex
	var firstErr error
	var confirmed int64
	fail := func(err error) {
		mu.Lock()
		if firstErr == nil {
			firstErr = err
		}
		mu.Unlock()
	}
	getErr := func() error {
		mu.Lock()
		defer mu.Unlock()
		return firstErr
	}
	if setCancel != nil {
		setCancel(func() {
			go func() { _, _ = call("fs_extract_abort", map[string]any{"id": id}) }()
		})
	}
	sem := make(chan struct{}, agentChunkWindow)
	var wg sync.WaitGroup
	var offset int64
	sendChunk := func(chunk []byte) error {
		if isCanceled() {
			return errors.New("__transfer_canceled__")
		}
		if err := getErr(); err != nil {
			return err
		}
		sem <- struct{}{}
		if isCanceled() {
			<-sem
			return errors.New("__transfer_canceled__")
		}
		off := offset
		offset += int64(len(chunk))
		data := encodeBase64(chunk)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			if _, err := call("fs_extract_chunk", map[string]any{"id": id, "offset": off, "data": data}); err != nil {
				fail(err)
				return
			}
			mu.Lock()
			confirmed += int64(len(chunk))
			n := confirmed
			mu.Unlock()
			progress(n)
		}()
		return nil
	}
	var buf []byte
	flush := func() error {
		if len(buf) == 0 {
			return nil
		}
		chunk := append([]byte(nil), buf...)
		buf = buf[:0]
		return sendChunk(chunk)
	}
	writeBytes := func(data []byte) error {
		for len(data) > 0 {
			space := agentChunkSize - len(buf)
			take := len(data)
			if take > space {
				take = space
			}
			buf = append(buf, data[:take]...)
			data = data[take:]
			if len(buf) == agentChunkSize {
				if err := flush(); err != nil {
					return err
				}
			}
		}
		return nil
	}
	var runErr error
	zeroPad := make([]byte, archiveTarBlock)
	readBuf := make([]byte, 256*1024)
	for _, en := range entries {
		if isCanceled() {
			runErr = errors.New("__transfer_canceled__")
			break
		}
		if err := getErr(); err != nil {
			runErr = err
			break
		}
		for _, blk := range archiveHeaderBlocks(en) {
			if err := writeBytes(blk); err != nil {
				runErr = err
				break
			}
		}
		if runErr != nil {
			break
		}
		if en.IsDir {
			continue
		}
		f, err := os.Open(en.AbsPath)
		if err != nil {
			runErr = err
			break
		}
		var read int64
		for read < en.Size {
			if isCanceled() {
				runErr = errors.New("__transfer_canceled__")
				break
			}
			want := int64(len(readBuf))
			if en.Size-read < want {
				want = en.Size - read
			}
			n, rerr := f.Read(readBuf[:want])
			if n > 0 {
				if err := writeBytes(readBuf[:n]); err != nil {
					runErr = err
					break
				}
				read += int64(n)
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				runErr = rerr
				break
			}
		}
		_ = f.Close()
		if runErr != nil {
			break
		}
		if read != en.Size {
			runErr = fmt.Errorf("源文件大小在传输中发生变化：%s", en.AbsPath)
			break
		}
		if pad := archivePadSize(en.Size); pad > 0 {
			if err := writeBytes(zeroPad[:pad]); err != nil {
				runErr = err
				break
			}
		}
	}
	if runErr == nil {
		if err := writeBytes(make([]byte, archiveTarTrailerSize)); err != nil {
			runErr = err
		}
	}
	if runErr == nil {
		runErr = flush()
	}
	wg.Wait()
	if runErr == nil {
		runErr = getErr()
	}
	if runErr != nil {
		_, _ = call("fs_extract_abort", map[string]any{"id": id})
		return runErr
	}
	if isCanceled() {
		_, _ = call("fs_extract_abort", map[string]any{"id": id})
		return errors.New("__transfer_canceled__")
	}
	if _, err := call("fs_extract_commit", map[string]any{"id": id}); err != nil {
		return err
	}
	return nil
}

// ---- archive download ----

type archiveEventReader struct {
	b          *DoxBridge
	sessionID  string
	container  string
	id         string
	ch         chan map[string]any
	cancelCh   chan struct{}
	isCanceled func() bool
	pending    []byte
	done       bool
	err        error
}

func (r *archiveEventReader) canceled() bool {
	select {
	case <-r.cancelCh:
		return true
	default:
	}
	return r.isCanceled != nil && r.isCanceled()
}

func (r *archiveEventReader) ack() {
	go func() {
		_, _ = r.b.ag.Call(r.sessionID, r.container, "fs_archive_ack", map[string]any{"id": r.id})
	}()
}

func (r *archiveEventReader) nextEvent() (map[string]any, error) {
	select {
	case <-r.cancelCh:
		return nil, errors.New("__transfer_canceled__")
	case ev, ok := <-r.ch:
		if !ok {
			return nil, errors.New("归档事件流已关闭")
		}
		return ev, nil
	}
}

func (r *archiveEventReader) fill() error {
	for len(r.pending) == 0 {
		if r.done {
			return io.EOF
		}
		if r.canceled() {
			return errors.New("__transfer_canceled__")
		}
		ev, err := r.nextEvent()
		if err != nil {
			return err
		}
		typ, _ := ev["type"].(string)
		switch typ {
		case "done":
			if em, _ := ev["error"].(string); em != "" {
				r.err = errors.New(em)
				r.done = true
				return r.err
			}
			r.done = true
			return io.EOF
		case "data":
			s, _ := ev["data"].(string)
			data, derr := decodeBase64Tolerant(s)
			if derr != nil {
				return derr
			}
			if len(data) > 0 {
				r.pending = data
			}
		}
	}
	return nil
}

func (r *archiveEventReader) Read(p []byte) (int, error) {
	if len(r.pending) == 0 {
		if err := r.fill(); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, io.EOF
			}
			return 0, err
		}
	}
	n := copy(p, r.pending)
	r.pending = r.pending[n:]
	if len(r.pending) == 0 {
		r.ack()
	}
	return n, nil
}

// finish drains remaining data/done frames after tar.Reader hit the trailer.
func (r *archiveEventReader) finish() error {
	for !r.done {
		if r.canceled() {
			return errors.New("__transfer_canceled__")
		}
		ev, err := r.nextEvent()
		if err != nil {
			return err
		}
		typ, _ := ev["type"].(string)
		if typ == "done" {
			if em, _ := ev["error"].(string); em != "" {
				return errors.New(em)
			}
			r.done = true
			return nil
		}
		if typ == "data" {
			r.ack()
		}
	}
	if r.err != nil {
		return r.err
	}
	return nil
}

func archiveSafeLocalJoin(root, name string) (string, bool) {
	clean := path.Clean(name)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	parts := strings.Split(clean, "/")
	for i, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", false
		}
		parts[i] = sanitizeName(seg)
	}
	dest := filepath.Join(append([]string{root}, parts...)...)
	rel, err := filepath.Rel(root, dest)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return dest, true
}

type archiveProgressWriter struct {
	w        io.Writer
	progress func(int64)
	count    int64
}

func (a *archiveProgressWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	if n > 0 {
		a.count += int64(n)
		a.progress(a.count)
	}
	return n, err
}

// archiveEnsureDir creates dir under root without following any existing
// symlink in the path, so extracted archives cannot write outside root through
// a pre-existing link.
func archiveEnsureDir(root, dir string, mode os.FileMode) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("归档目录越过目标根：%s", dir)
	}
	if rel == "." {
		return nil
	}
	if mode == 0 {
		mode = 0o755
	}
	cur := root
	for _, part := range strings.Split(rel, string(filepath.Separator)) {
		if part == "" || part == "." {
			continue
		}
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			if !os.IsNotExist(err) {
				return err
			}
			if err := os.Mkdir(cur, mode); err != nil && !os.IsExist(err) {
				return err
			}
			continue
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("归档父目录不是实际目录：%s", cur)
		}
	}
	return nil
}

func extractAgentArchive(r io.Reader, localDir string, progress func(int64)) error {
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(r)
	copyBuf := make([]byte, 256*1024)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		dest, ok := archiveSafeLocalJoin(localDir, hdr.Name)
		if !ok {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := archiveEnsureDir(localDir, dest, 0o755); err != nil {
				return err
			}
			if hdr.Mode&0o7777 != 0 {
				_ = os.Chmod(dest, os.FileMode(hdr.Mode&0o7777))
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := archiveEnsureDir(localDir, filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			if info, lerr := os.Lstat(dest); lerr == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("拒绝经符号链接写入：%s", dest)
				}
				if info.IsDir() {
					return fmt.Errorf("归档目标已是非空目录：%s", dest)
				}
			}
			mode := os.FileMode(hdr.Mode & 0o7777)
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				return err
			}
			w := &archiveProgressWriter{w: out, progress: progress}
			var copyErr error
			for {
				n, rerr := tr.Read(copyBuf)
				if n > 0 {
					if _, werr := w.Write(copyBuf[:n]); werr != nil {
						copyErr = werr
						break
					}
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					copyErr = rerr
					break
				}
			}
			closeErr := out.Close()
			if copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(dest)
				return copyErr
			}
			if hdr.Mode&0o7777 != 0 {
				_ = os.Chmod(dest, os.FileMode(hdr.Mode&0o7777))
			}
			if !hdr.ModTime.IsZero() {
				_ = os.Chtimes(dest, hdr.ModTime, hdr.ModTime)
			}
		case tar.TypeLink:
			src, ok := archiveSafeLocalJoin(localDir, hdr.Linkname)
			if !ok {
				return fmt.Errorf("tar 硬链接目标不合法：%s", hdr.Linkname)
			}
			if err := archiveEnsureDir(localDir, filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			if info, lerr := os.Lstat(dest); lerr == nil && (info.Mode()&os.ModeSymlink != 0 || info.IsDir()) {
				return fmt.Errorf("拒绝经符号链接或目录写入：%s", dest)
			}
			in, err := os.Open(src)
			if err != nil {
				return fmt.Errorf("tar 硬链接目标缺失：%s (%w)", hdr.Linkname, err)
			}
			mode := os.FileMode(hdr.Mode & 0o7777)
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
			if err != nil {
				_ = in.Close()
				return err
			}
			var copyErr error
			for {
				n, rerr := in.Read(copyBuf)
				if n > 0 {
					if _, werr := out.Write(copyBuf[:n]); werr != nil {
						copyErr = werr
						break
					}
				}
				if errors.Is(rerr, io.EOF) {
					break
				}
				if rerr != nil {
					copyErr = rerr
					break
				}
			}
			_ = in.Close()
			closeErr := out.Close()
			if copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(dest)
				return copyErr
			}
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
		case tar.TypeSymlink:
			// symlinks are not followed during downloads
		}
	}
}

func (b *DoxBridge) containerArchiveDownload(sessionID, containerName, remotePath, localDir string, progress func(int64), setCancel func(func()), isCanceled func() bool) error {
	call := func(method string, params map[string]any) ([]byte, error) {
		return b.ag.Call(sessionID, containerName, method, params)
	}
	if isCanceled() {
		return errors.New("__transfer_canceled__")
	}
	id := uuidString()
	ch, unregister := b.arch.register(sessionID, containerName, id)
	defer unregister()
	cancelCh := make(chan struct{})
	var cancelOnce sync.Once
	markCanceled := func() {
		cancelOnce.Do(func() {
			close(cancelCh)
			go func() { _, _ = call("fs_archive_cancel", map[string]any{"id": id}) }()
		})
	}
	if setCancel != nil {
		setCancel(markCanceled)
	}
	if isCanceled() {
		return errors.New("__transfer_canceled__")
	}
	if _, err := call("fs_archive_start", map[string]any{"id": id, "path": remotePath, "window": 16}); err != nil {
		return err
	}
	if isCanceled() {
		markCanceled()
		// The earlier cancel may have raced ahead of fs_archive_start; resend.
		go func() { _, _ = call("fs_archive_cancel", map[string]any{"id": id}) }()
		return errors.New("__transfer_canceled__")
	}
	reader := &archiveEventReader{
		b: b, sessionID: sessionID, container: containerName, id: id,
		ch: ch, cancelCh: cancelCh, isCanceled: isCanceled,
	}
	if err := extractAgentArchive(reader, localDir, progress); err != nil {
		markCanceled()
		if isCanceled() {
			return errors.New("__transfer_canceled__")
		}
		return err
	}
	if err := reader.finish(); err != nil {
		markCanceled()
		if isCanceled() {
			return errors.New("__transfer_canceled__")
		}
		return err
	}
	return nil
}
