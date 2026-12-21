package transfer

import (
	"archive/tar"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/sshsvc"
)

func (m *Manager) supportsTar(sessionID string) bool {
	m.tarMu.Lock()
	if ok, found := m.tarSupport[sessionID]; found {
		m.tarMu.Unlock()
		return ok
	}
	m.tarMu.Unlock()
	client := m.clientFor(sessionID)
	if client == nil {
		return false
	}
	if _, err := sshsvc.RunCapture(client, "command -v tar", 5*time.Second, 64*1024); err != nil {
		return false
	}
	m.tarMu.Lock()
	m.tarSupport[sessionID] = true
	m.tarMu.Unlock()
	return true
}

func (m *Manager) clientFor(sessionID string) *ssh.Client {
	if m.opts.GetClient == nil {
		return nil
	}
	return m.opts.GetClient(sessionID)
}

type progressReader struct {
	r io.Reader
	e *entry
	m *Manager
}

func (p *progressReader) Read(b []byte) (int, error) {
	if p.e.cancelRequested.Load() {
		return 0, errCanceled
	}
	n, err := p.r.Read(b)
	if n > 0 {
		p.m.mu.Lock()
		p.e.Transferred += int64(n)
		p.m.mu.Unlock()
		p.m.emitThrottled()
	}
	return n, err
}

type progressWriter struct {
	w io.Writer
	e *entry
	m *Manager
}

func (p *progressWriter) Write(b []byte) (int, error) {
	if p.e.cancelRequested.Load() {
		return 0, errCanceled
	}
	n, err := p.w.Write(b)
	if n > 0 {
		p.m.mu.Lock()
		p.e.Transferred += int64(n)
		p.m.mu.Unlock()
		p.m.emitThrottled()
	}
	return n, err
}

// EnqueueUpload queues an upload of a local file or folder to remoteDir.
func (m *Manager) EnqueueUpload(sessionID, localPath, remoteDir string) ([]Task, error) {
	st, err := os.Stat(localPath)
	if err != nil {
		return nil, err
	}
	if st.Mode().IsRegular() {
		e := m.createTask(sessionID, DirUpload, localPath, path.Join(remoteDir, filepath.Base(localPath)), st.Size(), "", "")
		e.run = func(e *entry) error { return m.runSFTPUpload(e) }
		m.push(e)
		return []Task{e.Task}, nil
	}
	if !st.IsDir() {
		return []Task{}, nil
	}
	rootName := filepath.Base(localPath)
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	if m.supportsTar(sessionID) {
		sc, err := m.opts.GetSFTP(sessionID)
		if err != nil {
			return nil, err
		}
		if err := sc.MkdirAll(remoteDir); err != nil {
			return nil, err
		}
		var entries []tarEntry
		completed, err := walkTarLocal(localPath, rootName, &entries, func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return m.gen != gen
		})
		if err != nil {
			return nil, err
		}
		if !completed {
			return []Task{}, nil
		}
		var total int64
		fileCount := 0
		for _, en := range entries {
			total += en.tarBytes()
			if !en.IsDir {
				fileCount++
			}
		}
		display := fmt.Sprintf("%s/（%d 个文件，整流模式）", rootName, fileCount)
		e := m.createTask(sessionID, DirUpload, localPath, path.Join(remoteDir, rootName), total, display, "")
		e.run = func(e *entry) error { return m.tarUpload(e, entries, remoteDir) }
		m.push(e)
		return []Task{e.Task}, nil
	}
	sc, err := m.opts.GetSFTP(sessionID)
	if err != nil {
		return nil, err
	}
	rootRemote := path.Join(remoteDir, rootName)
	createdDirs := map[string]bool{}
	if err := mkdirAllCached(sc, rootRemote, createdDirs); err != nil {
		return nil, err
	}
	files, err := walkLocalFiles(localPath, func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.gen != gen
	})
	if err != nil {
		return nil, err
	}
	created := []Task{}
	for _, f := range files {
		m.mu.Lock()
		stale := m.gen != gen
		m.mu.Unlock()
		if stale {
			break
		}
		remotePath := path.Join(rootRemote, toPosixRel(f.Rel))
		if err := mkdirAllCached(sc, path.Dir(remotePath), createdDirs); err != nil {
			return created, err
		}
		e := m.createTask(sessionID, DirUpload, f.Path, remotePath, f.Size, rootName+"/"+toPosixRel(f.Rel), "")
		e.run = func(e *entry) error { return m.runSFTPUpload(e) }
		m.push(e)
		created = append(created, e.Task)
	}
	return created, nil
}

func (m *Manager) currentGenSnapshot() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func mkdirAllCached(sc *sftp.Client, dir string, cache map[string]bool) error {
	if cache[dir] {
		return nil
	}
	if err := sc.MkdirAll(dir); err != nil {
		return err
	}
	cache[dir] = true
	return nil
}

// EnqueueDownload queues downloading a remote file to localPath.
func (m *Manager) EnqueueDownload(sessionID, remotePath, localPath string) (*Task, error) {
	if m.opts.GetSFTP == nil {
		return nil, errors.New("文件传输服务未就绪")
	}
	sc, err := m.opts.GetSFTP(sessionID)
	if err != nil {
		return nil, err
	}
	st, err := sc.Stat(remotePath)
	if err != nil {
		return nil, err
	}
	e := m.createTask(sessionID, DirDownload, localPath, remotePath, st.Size(), "", "")
	e.run = func(e *entry) error { return m.runSFTPDownload(e) }
	m.push(e)
	t := e.Task
	return &t, nil
}

// EnqueueDownloadDir queues downloading a remote folder into localDir.
func (m *Manager) EnqueueDownloadDir(sessionID, remotePath, localDir string) ([]Task, error) {
	if m.opts.GetSFTP == nil {
		return nil, errors.New("文件传输服务未就绪")
	}
	rootName := sanitizeWinName(path.Base(remotePath))
	rootLocal := filepath.Join(localDir, rootName)
	if m.supportsTar(sessionID) {
		if err := os.MkdirAll(rootLocal, 0o755); err != nil {
			return nil, err
		}
		total := m.duTotal(sessionID, remotePath)
		e := m.createTask(sessionID, DirDownload, rootLocal, remotePath, total, rootName+"/（整流模式）", "")
		e.run = func(e *entry) error { return m.tarDownload(e, remotePath, localDir) }
		m.push(e)
		return []Task{e.Task}, nil
	}
	sc, err := m.opts.GetSFTP(sessionID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(rootLocal, 0o755); err != nil {
		return nil, err
	}
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	stale := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.gen != gen
	}
	created := []Task{}
	var walk func(rDir, lDir, relDir string) error
	walk = func(rDir, lDir, relDir string) error {
		if stale() {
			return nil
		}
		items, err := sc.ReadDir(rDir)
		if err != nil {
			return err
		}
		if stale() {
			return nil
		}
		type sub struct{ rChild, lChild, rel string }
		var subs []sub
		for _, item := range items {
			if stale() {
				break
			}
			name := item.Name()
			if name == "." || name == ".." {
				continue
			}
			rChild := path.Join(rDir, name)
			rel := name
			if relDir != "" {
				rel = relDir + "/" + name
			}
			mode := item.Mode()
			if mode&os.ModeSymlink != 0 {
				continue
			}
			if mode.IsDir() {
				lChild := filepath.Join(lDir, sanitizeWinName(name))
				if err := os.MkdirAll(lChild, 0o755); err != nil {
					return err
				}
				subs = append(subs, sub{rChild, lChild, rel})
			} else {
				e := m.createTask(sessionID, DirDownload, filepath.Join(lDir, sanitizeWinName(name)), rChild, item.Size(), rootName+"/"+rel, "")
				e.run = func(e *entry) error { return m.runSFTPDownload(e) }
				m.push(e)
				created = append(created, e.Task)
			}
		}
		for _, s := range subs {
			if stale() {
				break
			}
			if err := walk(s.rChild, s.lChild, s.rel); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(remotePath, rootLocal, ""); err != nil {
		return created, err
	}
	if len(created) == 0 {
		e := m.createTask(sessionID, DirDownload, rootLocal, remotePath, 0, rootName+"/", "")
		m.settle(e, StatusDone)
		m.emit()
		created = append(created, e.Task)
	}
	return created, nil
}

func (m *Manager) runSFTPUpload(e *entry) error {
	if e.cancelRequested.Load() {
		return errCanceled
	}
	sc, err := m.opts.GetSFTP(e.SessionID)
	if err != nil {
		return err
	}
	in, err := os.Open(e.LocalPath)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	remote, err := sc.OpenFile(e.RemotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	m.mu.Lock()
	e.cancelFn = func() {
		_ = remote.Close()
		_ = in.Close()
	}
	m.mu.Unlock()
	pr := &progressReader{r: in, e: e, m: m}
	_, copyErr := remote.ReadFromWithConcurrency(pr, 32)
	closeErr := remote.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		if e.cancelRequested.Load() {
			_ = sc.Remove(e.RemotePath)
			return errCanceled
		}
		return copyErr
	}
	landed, err := sc.Stat(e.RemotePath)
	if err != nil {
		return err
	}
	if landed.Size() != st.Size() {
		return fmt.Errorf("上传校验失败：远端大小 %d，预期 %d", landed.Size(), st.Size())
	}
	return nil
}

func (m *Manager) runSFTPDownload(e *entry) error {
	if e.cancelRequested.Load() {
		return errCanceled
	}
	sc, err := m.opts.GetSFTP(e.SessionID)
	if err != nil {
		return err
	}
	remote, err := sc.Open(e.RemotePath)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(e.LocalPath), 0o755); err != nil {
		remote.Close()
		return err
	}
	// localPath may be a WSL logical path; bridge resolves via ToNative callback.
	dest := e.LocalPath
	if m.opts.ToNative != nil && m.opts.IsLocal != nil && m.opts.IsLocal(e.SessionID) {
		if n, err := m.opts.ToNative(e.SessionID, dest); err == nil {
			dest = n
		}
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		remote.Close()
		return err
	}
	m.mu.Lock()
	e.cancelFn = func() {
		_ = remote.Close()
		_ = out.Close()
	}
	m.mu.Unlock()
	pw := &progressWriter{w: out, e: e, m: m}
	_, copyErr := remote.WriteTo(pw)
	closeErr := out.Close()
	remote.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		if e.cancelRequested.Load() {
			_ = os.Remove(dest)
			return errCanceled
		}
		return copyErr
	}
	return nil
}

// --- tar streaming ---

type tarEntry struct {
	Path    string
	Name    string // posix tar name; dirs end in '/'
	Size    int64
	Mode    int64
	ModTime time.Time
	IsDir   bool
}

func tarPad(n int64) int64 {
	if n%512 == 0 {
		return 0
	}
	return 512 - n%512
}

func (t tarEntry) tarBytes() int64 {
	return 512 + t.Size + tarPad(t.Size)
}

func walkTarLocal(localRoot, rootName string, out *[]tarEntry, isCanceled func() bool) (bool, error) {
	pushDir := func(absPath, tarName string) error {
		st, err := os.Stat(absPath)
		if err != nil {
			return err
		}
		*out = append(*out, tarEntry{Path: absPath, Name: strings.TrimSuffix(tarName, "/") + "/", Mode: int64(st.Mode().Perm()), ModTime: st.ModTime(), IsDir: true})
		return nil
	}
	if err := pushDir(localRoot, rootName); err != nil {
		return false, err
	}
	var walk func(dir, relDir string) (bool, error)
	walk = func(dir, relDir string) (bool, error) {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return false, err
		}
		for _, ent := range entries {
			if isCanceled != nil && isCanceled() {
				return false, nil
			}
			full := filepath.Join(dir, ent.Name())
			rel := ent.Name()
			if relDir != "" {
				rel = relDir + "/" + ent.Name()
			}
			tarName := rootName + "/" + toPosixRel(rel)
			if ent.IsDir() {
				if err := pushDir(full, tarName); err != nil {
					return false, err
				}
				if ok, err := walk(full, rel); err != nil || !ok {
					return ok, err
				}
			} else if ent.Type().IsRegular() {
				st, err := ent.Info()
				if err != nil {
					return false, err
				}
				*out = append(*out, tarEntry{Path: full, Name: tarName, Size: st.Size(), Mode: int64(st.Mode().Perm()), ModTime: st.ModTime()})
			}
		}
		return true, nil
	}
	return walk(localRoot, "")
}

func (m *Manager) tarUpload(e *entry, entries []tarEntry, remoteDir string) error {
	client := m.clientFor(e.SessionID)
	if client == nil {
		return errors.New("会话已断开")
	}
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return err
	}
	var stderr limitedBuffer
	sess.Stderr = &stderr
	if err := sess.Start("tar -xf - -C " + shQuote(remoteDir)); err != nil {
		return err
	}
	m.mu.Lock()
	e.cancelFn = func() { _ = sess.Close() }
	m.mu.Unlock()
	if e.cancelRequested.Load() {
		_ = sess.Close()
		return errCanceled
	}
	tw := tar.NewWriter(stdin)
	var werr error
	for _, en := range entries {
		if e.cancelRequested.Load() {
			werr = errCanceled
			break
		}
		hdr := &tar.Header{
			Name:     en.Name,
			Mode:     en.Mode & 0o777,
			ModTime:  en.ModTime,
			Typeflag: tar.TypeReg,
			Size:     en.Size,
		}
		if en.IsDir {
			hdr.Typeflag = tar.TypeDir
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			werr = err
			break
		}
		if en.IsDir {
			continue
		}
		f, err := os.Open(en.Path)
		if err != nil {
			werr = err
			break
		}
		buf := make([]byte, 256*1024)
		for {
			if e.cancelRequested.Load() {
				werr = errCanceled
				break
			}
			n, rerr := f.Read(buf)
			if n > 0 {
				if _, werr2 := tw.Write(buf[:n]); werr2 != nil {
					werr = werr2
					break
				}
				m.mu.Lock()
				e.Transferred += int64(n)
				m.mu.Unlock()
				m.emitThrottled()
			}
			if rerr == io.EOF {
				break
			}
			if rerr != nil {
				werr = rerr
				break
			}
		}
		_ = f.Close()
		if werr != nil {
			break
		}
	}
	if werr == nil {
		werr = tw.Close()
	}
	_ = stdin.Close()
	if werr != nil {
		_ = sess.Close()
		if e.cancelRequested.Load() {
			return errCanceled
		}
		return werr
	}
	waitErr := sess.Wait()
	if e.cancelRequested.Load() {
		return errCanceled
	}
	if waitErr != nil {
		if code, ok := exitStatus(waitErr); ok {
			detail := firstLine(stderr.String())
			if detail != "" {
				return errors.New(detail)
			}
			return fmt.Errorf("远端 tar 退出码 %d", code)
		}
		return waitErr
	}
	return nil
}

func exitStatus(err error) (int, bool) {
	var ee *ssh.ExitError
	if errors.As(err, &ee) {
		return ee.ExitStatus(), true
	}
	var missing *ssh.ExitMissingError
	if errors.As(err, &missing) {
		return -1, false
	}
	return 0, false
}

func (m *Manager) Generation() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen
}

func (m *Manager) IsStale(gen int64) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.gen != gen
}

// EnqueueCommandTar queues a directory download whose tar bytes are produced by
// an arbitrary remote command (e.g. container raw-tar through docker exec).
func (m *Manager) EnqueueCommandTar(sessionID, localDir, remotePath, display, command string) (*Task, error) {
	if m.clientFor(sessionID) == nil {
		return nil, errors.New("会话已断开")
	}
	e := m.createTask(sessionID, DirDownload, localDir, remotePath, 0, display, "")
	localCopy := localDir
	cmdCopy := command
	e.run = func(e *entry) error {
		client := m.clientFor(e.SessionID)
		if client == nil {
			return errors.New("会话已断开")
		}
		return m.runTarStream(e, client, localCopy, cmdCopy)
	}
	m.push(e)
	t := e.Task
	return &t, nil
}

func (m *Manager) tarDownload(e *entry, remotePath, localDir string) error {
	client := m.clientFor(e.SessionID)
	if client == nil {
		return errors.New("会话已断开")
	}
	cmd := "tar -cf - -C " + shQuote(path.Dir(remotePath)) + " -- " + shQuote(path.Base(remotePath))
	return m.runTarStream(e, client, localDir, cmd)
}

func (m *Manager) runTarStream(e *entry, client *ssh.Client, localDir, cmd string) error {
	sess, err := client.NewSession()
	if err != nil {
		return err
	}
	defer sess.Close()
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr limitedBuffer
	sess.Stderr = &stderr
	if err := sess.Start(cmd); err != nil {
		return err
	}
	m.mu.Lock()
	e.cancelFn = func() { _ = sess.Close() }
	m.mu.Unlock()
	if e.cancelRequested.Load() {
		_ = sess.Close()
		return errCanceled
	}
	if err := os.MkdirAll(localDir, 0o755); err != nil {
		return err
	}
	tr := tar.NewReader(stdout)
	copyBuf := make([]byte, 256*1024)
	var currentPath string
	var failed error
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			if e.cancelRequested.Load() {
				failed = errCanceled
			} else {
				failed = err
			}
			break
		}
		dest, ok := safeLocalJoin(localDir, hdr.Name)
		if !ok {
			continue
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := safeMkdirAll(localDir, dest, 0o755); err != nil {
				failed = err
			}
		case tar.TypeReg, tar.TypeRegA:
			if err := safeMkdirAll(localDir, filepath.Dir(dest), 0o755); err != nil {
				failed = err
				break
			}
			if info, lerr := os.Lstat(dest); lerr == nil && (info.Mode()&os.ModeSymlink != 0 || info.IsDir()) {
				failed = fmt.Errorf("拒绝经符号链接或目录写入：%s", dest)
				break
			}
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(hdr.Mode&0o777))
			if err != nil {
				failed = err
				break
			}
			currentPath = dest
			for {
				if e.cancelRequested.Load() {
					failed = errCanceled
					break
				}
				n, rerr := tr.Read(copyBuf)
				if n > 0 {
					if _, werr := out.Write(copyBuf[:n]); werr != nil {
						failed = werr
						break
					}
					m.mu.Lock()
					e.Transferred += int64(n)
					m.mu.Unlock()
					m.emitThrottled()
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					failed = rerr
					break
				}
			}
			_ = out.Close()
			if failed != nil {
				_ = os.Remove(dest)
			}
		case tar.TypeLink:
			linkTarget, ok := safeLocalJoin(localDir, hdr.Linkname)
			if !ok {
				failed = fmt.Errorf("tar 硬链接目标不合法：%s", hdr.Linkname)
				break
			}
			if err := safeMkdirAll(localDir, filepath.Dir(dest), 0o755); err != nil {
				failed = err
				break
			}
			if info, lerr := os.Lstat(dest); lerr == nil && (info.Mode()&os.ModeSymlink != 0 || info.IsDir()) {
				failed = fmt.Errorf("拒绝经符号链接或目录写入：%s", dest)
				break
			}
			src, err := os.Open(linkTarget)
			if err != nil {
				failed = fmt.Errorf("tar 硬链接目标缺失：%s (%w)", hdr.Linkname, err)
				break
			}
			out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, os.FileMode(hdr.Mode&0o777))
			if err != nil {
				_ = src.Close()
				failed = err
				break
			}
			var copyErr error
			for {
				n, rerr := src.Read(copyBuf)
				if n > 0 {
					if _, werr := out.Write(copyBuf[:n]); werr != nil {
						copyErr = werr
						break
					}
				}
				if rerr == io.EOF {
					break
				}
				if rerr != nil {
					copyErr = rerr
					break
				}
			}
			_ = src.Close()
			closeErr := out.Close()
			if copyErr == nil {
				copyErr = closeErr
			}
			if copyErr != nil {
				_ = os.Remove(dest)
				failed = copyErr
			}
		case tar.TypeXGlobalHeader, tar.TypeXHeader, tar.TypeGNULongName, tar.TypeGNULongLink:
			// metadata handled internally by archive/tar
		case tar.TypeSymlink:
			// symlinks are not followed during downloads
		}
		if failed != nil {
			break
		}
	}
	if failed != nil {
		_ = sess.Close()
		if e.cancelRequested.Load() || errors.Is(failed, errCanceled) {
			return errCanceled
		}
		return failed
	}
	waitErr := sess.Wait()
	if e.cancelRequested.Load() {
		if currentPath != "" {
			// completed files are kept, matching desktop semantics
		}
		return errCanceled
	}
	if waitErr != nil {
		if code, ok := exitStatus(waitErr); ok {
			detail := firstLine(stderr.String())
			if detail != "" {
				return errors.New(detail)
			}
			return fmt.Errorf("远端 tar 退出码 %d", code)
		}
		return waitErr
	}
	return nil
}

// safeMkdirAll creates dir under root without following pre-existing symlinks.
func safeMkdirAll(root, dir string, mode os.FileMode) error {
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("目标目录越过下载根：%s", dir)
	}
	if rel == "." {
		return nil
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
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("下载父目录不是实际目录：%s", cur)
		}
	}
	return nil
}

func safeLocalJoin(root, name string) (string, bool) {
	// Only '/' separates archive entries; a backslash is a legal POSIX filename
	// char and must not restructure the tree (Windows sanitizeWinName rewrites it).
	clean := path.Clean(name)
	if clean == "." || clean == "/" || clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", false
	}
	parts := strings.Split(clean, "/")
	for i, p := range parts {
		parts[i] = sanitizeWinName(p)
	}
	dest := filepath.Join(append([]string{root}, parts...)...)
	rel, err := filepath.Rel(root, dest)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return dest, true
}

type limitedBuffer struct {
	buf []byte
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	const max = 4096
	if len(l.buf) < max {
		remain := max - len(l.buf)
		if len(p) > remain {
			l.buf = append(l.buf, p[:remain]...)
		} else {
			l.buf = append(l.buf, p...)
		}
	}
	return len(p), nil
}

func (l *limitedBuffer) String() string { return string(l.buf) }

func (m *Manager) duTotal(sessionID, remotePath string) int64 {
	client := m.clientFor(sessionID)
	if client == nil {
		return 0
	}
	quoted := shQuote(remotePath)
	cmd := fmt.Sprintf("(du -sb %s 2>/dev/null || du -sk %s 2>/dev/null | awk '{print $1 * 1024}')", quoted, quoted)
	res, err := sshsvc.RunCapture(client, cmd, 60*time.Second, 1<<20)
	if err != nil {
		return 0
	}
	fields := strings.Fields(res.Stdout)
	if len(fields) == 0 {
		return 0
	}
	var n int64
	for _, c := range fields[0] {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int64(c-'0')
	}
	return n
}
