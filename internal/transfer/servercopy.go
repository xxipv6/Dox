package transfer

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/xxipv6/Dox/internal/sshsvc"
)

var (
	p2pHostRe = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,253}$`)
	p2pUserRe = regexp.MustCompile(`^[a-zA-Z0-9._-]{1,64}$`)
)

type p2pSession struct {
	keyPath string
	marker  string
	sshBase string
}

func (m *Manager) machineID(sessionID string) string {
	m.machineMu.Lock()
	if id, ok := m.machineIDs[sessionID]; ok {
		m.machineMu.Unlock()
		return id
	}
	m.machineMu.Unlock()
	client := m.clientFor(sessionID)
	if client == nil {
		return ""
	}
	id := ""
	res, err := sshsvc.RunCapture(client, `(cat /etc/machine-id 2>/dev/null || cat /var/lib/dbus/machine-id 2>/dev/null; cat /proc/sys/kernel/random/boot_id 2>/dev/null) | tr "\n" " "`, 5*time.Second, 64*1024)
	if err == nil {
		id = strings.TrimSpace(res.Stdout)
	}
	m.machineMu.Lock()
	m.machineIDs[sessionID] = id
	m.machineMu.Unlock()
	return id
}

func (m *Manager) p2pLock(sessionID string) *sync.Mutex {
	v, _ := m.p2pLocks.LoadOrStore(sessionID, &sync.Mutex{})
	return v.(*sync.Mutex)
}

// EnqueueServerCopy copies paths between two remote sessions.
func (m *Manager) EnqueueServerCopy(srcSessionID string, paths []string, dstSessionID, dstDir string, allowP2p bool) ([]Task, error) {
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	dstSFTP, err := m.opts.GetSFTP(dstSessionID)
	if err != nil {
		return nil, err
	}
	if err := dstSFTP.MkdirAll(dstDir); err != nil {
		return nil, err
	}
	groups := map[string][]string{}
	var groupOrder []string
	for _, p := range paths {
		parent := path.Dir(p)
		if _, ok := groups[parent]; !ok {
			groupOrder = append(groupOrder, parent)
		}
		groups[parent] = append(groups[parent], path.Base(p))
	}
	guard := func() error {
		for _, p := range paths {
			if dstDir == p || strings.HasPrefix(dstDir, strings.TrimSuffix(p, "/")+"/") {
				return fmt.Errorf("不能把「%s」复制到它自己里面", path.Base(p))
			}
		}
		return nil
	}

	// Level 1: same machine → server-side cp -a, zero network traffic.
	if srcSessionID == dstSessionID {
		if err := guard(); err != nil {
			return nil, err
		}
		return m.enqueueCpGroups(srcSessionID, dstSessionID, groups, groupOrder, dstDir, gen), nil
	}
	if midA, midB := m.machineID(srcSessionID), m.machineID(dstSessionID); midA != "" && midA == midB {
		if err := guard(); err != nil {
			return nil, err
		}
		return m.enqueueCpGroups(srcSessionID, dstSessionID, groups, groupOrder, dstDir, gen), nil
	}

	useTar := m.supportsTar(srcSessionID) && m.supportsTar(dstSessionID)
	if useTar {
		created := []Task{}
		for _, parent := range groupOrder {
			m.mu.Lock()
			stale := m.gen != gen
			m.mu.Unlock()
			if stale {
				break
			}
			names := groups[parent]
			total := m.duGroupTotal(srcSessionID, parent, names)
			display := fmt.Sprintf("%s（互传整流）", names[0])
			if len(names) > 1 {
				display = fmt.Sprintf("%s 等 %d 项（互传整流）", names[0], len(names))
			}
			e := m.createTask(dstSessionID, DirUpload, srcSessionID+":"+parent, path.Join(dstDir, names[0]), total, display, "")
			parentCopy, namesCopy := parent, append([]string(nil), names...)
			var target *P2PTarget
			if allowP2p && m.opts.P2PTarget != nil {
				target = m.opts.P2PTarget(dstSessionID)
			}
			e.run = func(e *entry) error {
				var p2p *p2pSession
				if target != nil {
					p2p = m.prepareP2p(srcSessionID, dstSessionID, target)
				}
				if e.cancelRequested.Load() {
					if p2p != nil {
						m.cleanupP2p(srcSessionID, dstSessionID, p2p)
					}
					return errCanceled
				}
				if p2p != nil {
					m.mu.Lock()
					base := strings.TrimSuffix(e.FileName, "（互传整流）")
					e.FileName = base + "（P2P 直传）"
					m.mu.Unlock()
					m.emit()
					defer m.cleanupP2p(srcSessionID, dstSessionID, p2p)
					return m.p2pCopy(e, srcSessionID, p2p, parentCopy, namesCopy, dstDir)
				}
				m.mu.Lock()
				base := strings.TrimSuffix(e.FileName, "（互传整流）")
				e.FileName = base + "（互传中继）"
				m.mu.Unlock()
				m.emit()
				return m.tarRelay(e, srcSessionID, parentCopy, namesCopy, dstDir)
			}
			m.push(e)
			created = append(created, e.Task)
		}
		return created, nil
	}

	// Slow path: per-file SFTP relay.
	srcSFTP, err := m.opts.GetSFTP(srcSessionID)
	if err != nil {
		return nil, err
	}
	created := []Task{}
	createdDirs := map[string]bool{}
	var walk func(rPath, rel string) error
	stale := func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.gen != gen
	}
	walk = func(rPath, rel string) error {
		if stale() {
			return nil
		}
		st, err := srcSFTP.Lstat(rPath)
		if err != nil {
			return err
		}
		if stale() {
			return nil
		}
		if st.Mode()&os.ModeSymlink != 0 {
			return nil
		}
		if !st.IsDir() {
			dstPath := path.Join(dstDir, rel)
			if stale() {
				return nil
			}
			if err := mkdirAllCached(dstSFTP, path.Dir(dstPath), createdDirs); err != nil {
				return err
			}
			if stale() {
				return nil
			}
			e := m.createTask(dstSessionID, DirUpload, rPath, dstPath, st.Size(), rel, "")
			srcID := srcSessionID
			e.run = func(e *entry) error { return m.fileRelay(e, srcID) }
			m.push(e)
			created = append(created, e.Task)
			return nil
		}
		if stale() {
			return nil
		}
		if err := mkdirAllCached(dstSFTP, path.Join(dstDir, rel), createdDirs); err != nil {
			return err
		}
		if stale() {
			return nil
		}
		items, err := srcSFTP.ReadDir(rPath)
		if err != nil {
			return err
		}
		if stale() {
			return nil
		}
		for _, item := range items {
			if stale() {
				break
			}
			name := item.Name()
			if name == "." || name == ".." {
				continue
			}
			if err := walk(path.Join(rPath, name), rel+"/"+name); err != nil {
				return err
			}
		}
		return nil
	}
	for _, p := range paths {
		if err := walk(p, path.Base(p)); err != nil {
			return created, err
		}
	}
	return created, nil
}

func (m *Manager) enqueueCpGroups(srcSessionID, dstSessionID string, groups map[string][]string, groupOrder []string, dstDir string, gen int64) []Task {
	created := []Task{}
	for _, parent := range groupOrder {
		m.mu.Lock()
		stale := m.gen != gen
		m.mu.Unlock()
		if stale {
			break
		}
		names := groups[parent]
		total := m.duGroupTotal(srcSessionID, parent, names)
		display := names[0] + "（同台直连）"
		if len(names) > 1 {
			display = fmt.Sprintf("%s 等 %d 项（同台直连）", names[0], len(names))
		}
		e := m.createTask(dstSessionID, DirUpload, srcSessionID+":"+parent, path.Join(dstDir, names[0]), total, display, "")
		pCopy, nCopy := parent, append([]string(nil), names...)
		e.run = func(e *entry) error { return m.cpWithin(e, srcSessionID, pCopy, nCopy, dstDir) }
		m.push(e)
		created = append(created, e.Task)
	}
	return created
}

func (m *Manager) duGroupTotal(sessionID, parent string, names []string) int64 {
	client := m.clientFor(sessionID)
	if client == nil {
		return 0
	}
	parts := make([]string, len(names))
	for i, n := range names {
		parts[i] = shQuote(path.Join(parent, n))
	}
	cmd := fmt.Sprintf("du -sk -- %s 2>/dev/null | awk '{s+=$1} END {print s*1024}'", strings.Join(parts, " "))
	res, err := sshsvc.RunCapture(client, cmd, 60*time.Second, 1<<20)
	if err != nil {
		return 0
	}
	var n int64
	for _, c := range strings.TrimSpace(res.Stdout) {
		if c < '0' || c > '9' {
			break
		}
		n = n*10 + int64(c-'0')
	}
	return n
}

type execHandle struct {
	sess   *ssh.Session
	stderr limitedBuffer
	done   chan error
}

func (h *execHandle) cancel() {
	if h != nil && h.sess != nil {
		_ = h.sess.Close()
	}
}

func (m *Manager) startExec(client *ssh.Client, cmd string, e *entry) (*execHandle, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	h := &execHandle{sess: sess, done: make(chan error, 1)}
	sess.Stderr = &h.stderr
	if err := sess.Start(cmd); err != nil {
		sess.Close()
		return nil, err
	}
	m.mu.Lock()
	if e != nil {
		e.cancelFn = h.cancel
	}
	m.mu.Unlock()
	go func() { h.done <- sess.Wait() }()
	return h, nil
}

func execFailure(label string, err error, stderr string) error {
	if err == nil {
		return nil
	}
	if code, ok := exitStatus(err); ok {
		detail := firstLine(stderr)
		if detail != "" {
			return errors.New(detail)
		}
		return fmt.Errorf("%s退出码 %d", label, code)
	}
	return err
}

func (m *Manager) cpWithin(e *entry, sessionID, parent string, names []string, dstDir string) error {
	client := m.clientFor(sessionID)
	if client == nil {
		return errors.New("会话已断开")
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = shQuote(path.Join(parent, n))
	}
	cmd := fmt.Sprintf("cp -a -- %s %s", strings.Join(quoted, " "), shQuote(strings.TrimSuffix(dstDir, "/")+"/"))
	h, err := m.startExec(client, cmd, e)
	if err != nil {
		return err
	}
	werr := <-h.done
	if e.cancelRequested.Load() {
		return errCanceled
	}
	if werr != nil {
		if code, ok := exitStatus(werr); ok {
			detail := firstLine(h.stderr.String())
			if detail != "" {
				return fmt.Errorf("同台复制失败：%s", detail)
			}
			return fmt.Errorf("同台复制失败（cp 退出码 %d）", code)
		}
		return werr
	}
	return nil
}

func (m *Manager) prepareP2p(srcSessionID, dstSessionID string, target *P2PTarget) *p2pSession {
	srcClient := m.clientFor(srcSessionID)
	dstClient := m.clientFor(dstSessionID)
	if srcClient == nil || dstClient == nil {
		return nil
	}
	if !p2pHostRe.MatchString(target.Host) || !p2pUserRe.MatchString(target.Username) || target.Port <= 0 || target.Port >= 65536 {
		return nil
	}
	short := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	keyPath := "/tmp/.dox-p2p-" + short
	marker := "dox-p2p-" + short
	cleanup := func() { m.cleanupP2p(srcSessionID, dstSessionID, &p2pSession{keyPath: keyPath, marker: marker}) }
	if _, err := sshsvc.RunCapture(srcClient, "command -v ssh && command -v tar", 5*time.Second, 64*1024); err != nil {
		cleanup()
		return nil
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		cleanup()
		return nil
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		cleanup()
		return nil
	}
	pubLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey()))) + " " + marker
	lock := m.p2pLock(dstSessionID)
	lock.Lock()
	dstCmd := `mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys && ` +
		`f=~/.ssh/authorized_keys && t=$(mktemp) && (grep -v 'dox-p2p-' "$f" > "$t" || true) && cat "$t" > "$f" && rm -f "$t" && ` +
		`printf '%s\n' ` + shQuote(pubLine) + ` >> "$f"`
	_, err = sshsvc.RunCapture(dstClient, dstCmd, 10*time.Second, 1<<20)
	lock.Unlock()
	if err != nil {
		cleanup()
		return nil
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		cleanup()
		return nil
	}
	privPEM := pem.EncodeToMemory(block)
	b64 := base64.StdEncoding.EncodeToString(privPEM)
	uploadCmd := fmt.Sprintf("(umask 077; echo %s | base64 -d > %s)", shQuote(b64), keyPath)
	if _, err := sshsvc.RunCapture(srcClient, uploadCmd, 10*time.Second, 1<<20); err != nil {
		cleanup()
		return nil
	}
	sshBase := fmt.Sprintf("ssh -i %s -o BatchMode=yes -o StrictHostKeyChecking=accept-new -o ConnectTimeout=8 -p %d %s@%s",
		keyPath, target.Port, target.Username, target.Host)
	if _, err := sshsvc.RunCapture(srcClient, sshBase+" true", 20*time.Second, 1<<20); err != nil {
		cleanup()
		return nil
	}
	return &p2pSession{keyPath: keyPath, marker: marker, sshBase: sshBase}
}

func (m *Manager) p2pCopy(e *entry, srcSessionID string, p2p *p2pSession, parent string, names []string, dstDir string) error {
	client := m.clientFor(srcSessionID)
	if client == nil {
		return errors.New("源会话已断开")
	}
	remoteCmd := "tar -xf - -C " + shQuote(dstDir)
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = shQuote(n)
	}
	cmd := fmt.Sprintf("tar -cf - -C %s -- %s | %s %s", shQuote(parent), strings.Join(quoted, " "), p2p.sshBase, shQuote(remoteCmd))
	h, err := m.startExec(client, cmd, e)
	if err != nil {
		return err
	}
	werr := <-h.done
	if e.cancelRequested.Load() {
		return errCanceled
	}
	if werr != nil {
		if code, ok := exitStatus(werr); ok {
			detail := firstLine(h.stderr.String())
			if detail != "" {
				return fmt.Errorf("直传失败：%s", detail)
			}
			return fmt.Errorf("直传失败（A 侧管道退出码 %d）", code)
		}
		return werr
	}
	return nil
}

func (m *Manager) cleanupP2p(srcSessionID, dstSessionID string, p2p *p2pSession) {
	if srcClient := m.clientFor(srcSessionID); srcClient != nil {
		_, _ = sshsvc.RunCapture(srcClient, "rm -f "+p2p.keyPath, 5*time.Second, 64*1024)
	}
	lock := m.p2pLock(dstSessionID)
	lock.Lock()
	defer lock.Unlock()
	if dstClient := m.clientFor(dstSessionID); dstClient != nil {
		cmd := fmt.Sprintf(`f=~/.ssh/authorized_keys; t=$(mktemp) && (grep -v %s "$f" > "$t" || true) && cat "$t" > "$f" && rm -f "$t"`, shQuote(p2p.marker))
		_, _ = sshsvc.RunCapture(dstClient, cmd, 10*time.Second, 1<<20)
	}
}

func (m *Manager) tarRelay(e *entry, srcSessionID, srcParent string, names []string, dstDir string) error {
	srcClient := m.clientFor(srcSessionID)
	dstClient := m.clientFor(e.SessionID)
	if srcClient == nil || dstClient == nil {
		return errors.New("会话已断开")
	}
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = shQuote(n)
	}
	srcCmd := fmt.Sprintf("tar -cf - -C %s -- %s", shQuote(srcParent), strings.Join(quoted, " "))
	dstCmd := "tar -xf - -C " + shQuote(dstDir)

	srcSess, err := srcClient.NewSession()
	if err != nil {
		return err
	}
	var srcErrBuf limitedBuffer
	srcSess.Stderr = &srcErrBuf
	srcOut, err := srcSess.StdoutPipe()
	if err != nil {
		srcSess.Close()
		return err
	}
	if err := srcSess.Start(srcCmd); err != nil {
		srcSess.Close()
		return err
	}
	srcDone := make(chan error, 1)
	go func() { srcDone <- srcSess.Wait() }()

	dstSess, err := dstClient.NewSession()
	if err != nil {
		_ = srcSess.Close()
		<-srcDone
		return err
	}
	var dstErrBuf limitedBuffer
	dstSess.Stderr = &dstErrBuf
	dstIn, err := dstSess.StdinPipe()
	if err != nil {
		dstSess.Close()
		_ = srcSess.Close()
		<-srcDone
		return err
	}
	if err := dstSess.Start(dstCmd); err != nil {
		dstSess.Close()
		_ = srcSess.Close()
		<-srcDone
		return err
	}
	dstDone := make(chan error, 1)
	go func() { dstDone <- dstSess.Wait() }()

	m.mu.Lock()
	e.cancelFn = func() {
		_ = srcSess.Close()
		_ = dstSess.Close()
	}
	m.mu.Unlock()
	if e.cancelRequested.Load() {
		_ = srcSess.Close()
		_ = dstSess.Close()
	}

	buf := make([]byte, 256*1024)
	var copyErr error
	for {
		if e.cancelRequested.Load() {
			copyErr = errCanceled
			break
		}
		n, rerr := srcOut.Read(buf)
		if n > 0 {
			if _, werr := dstIn.Write(buf[:n]); werr != nil {
				if e.cancelRequested.Load() {
					copyErr = errCanceled
				} else {
					copyErr = werr
				}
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
			copyErr = rerr
			break
		}
	}
	_ = dstIn.Close()
	if copyErr != nil {
		_ = srcSess.Close()
		_ = dstSess.Close()
		<-srcDone
		<-dstDone
		if e.cancelRequested.Load() || errors.Is(copyErr, errCanceled) {
			return errCanceled
		}
		return copyErr
	}
	srcWerr := <-srcDone
	dstWerr := <-dstDone
	if e.cancelRequested.Load() {
		return errCanceled
	}
	if srcWerr != nil {
		if _, ok := exitStatus(srcWerr); ok {
			detail := firstLine(srcErrBuf.String())
			if detail != "" {
				return errors.New(detail)
			}
			return fmt.Errorf("源侧 tar 退出码 %v", srcWerr)
		}
		return fmt.Errorf("源侧连接中断，传输未完成")
	}
	if dstWerr != nil {
		if code, ok := exitStatus(dstWerr); ok {
			detail := firstLine(dstErrBuf.String())
			if detail != "" {
				return errors.New(detail)
			}
			return fmt.Errorf("目标侧 tar 退出码 %d", code)
		}
		return fmt.Errorf("目标侧连接中断，传输未完成")
	}
	return nil
}

func (m *Manager) fileRelay(e *entry, srcSessionID string) error {
	if e.cancelRequested.Load() {
		return errCanceled
	}
	srcSFTP, err := m.opts.GetSFTP(srcSessionID)
	if err != nil {
		return err
	}
	dstSFTP, err := m.opts.GetSFTP(e.SessionID)
	if err != nil {
		return err
	}
	srcFile, err := srcSFTP.Open(e.LocalPath)
	if err != nil {
		return err
	}
	defer srcFile.Close()
	dstFile, err := dstSFTP.OpenFile(e.RemotePath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		return err
	}
	m.mu.Lock()
	e.cancelFn = func() {
		_ = srcFile.Close()
		_ = dstFile.Close()
	}
	m.mu.Unlock()
	pw := &progressWriter{w: dstFile, e: e, m: m}
	_, copyErr := srcFile.WriteTo(pw)
	closeErr := dstFile.Close()
	if copyErr == nil {
		copyErr = closeErr
	}
	if copyErr != nil {
		if e.cancelRequested.Load() {
			_ = dstSFTP.Remove(e.RemotePath)
			return errCanceled
		}
		return copyErr
	}
	return nil
}
