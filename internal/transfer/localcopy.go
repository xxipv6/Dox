package transfer

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

type LocalFileItem struct {
	Path string
	Size int64
	Rel  string
}

func walkLocalFiles(root string, isCanceled func() bool) ([]LocalFileItem, error) {
	out := []LocalFileItem{}
	var walk func(dir, relDir string) error
	walk = func(dir, relDir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, ent := range entries {
			if isCanceled() {
				return nil
			}
			full := filepath.Join(dir, ent.Name())
			rel := ent.Name()
			if relDir != "" {
				rel = relDir + "/" + ent.Name()
			}
			if ent.IsDir() {
				if err := walk(full, rel); err != nil {
					return err
				}
			} else if ent.Type().IsRegular() {
				st, err := ent.Info()
				if err != nil {
					continue
				}
				out = append(out, LocalFileItem{Path: full, Size: st.Size(), Rel: rel})
			}
			// symlinks and other special files are skipped
		}
		return nil
	}
	if err := walk(root, ""); err != nil {
		return nil, err
	}
	return out, nil
}

func sameOrInside(parent, child string) bool {
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel))
}

// EnqueueLocalCopy copies local (possibly WSL-logical) paths into destDir on
// the same local session. Existing names are bumped rather than overwritten
// and symlinks are skipped, matching the desktop semantics.
func (m *Manager) EnqueueLocalCopy(sessionID string, sources []string, destDir string) ([]Task, error) {
	m.mu.Lock()
	gen := m.gen
	m.mu.Unlock()
	isWsl := m.opts.IsWsl != nil && m.opts.IsWsl(sessionID)
	destIsWsl := isWsl && strings.HasPrefix(destDir, "/")
	if isWsl && !destIsWsl && !filepath.IsAbs(destDir) {
		return nil, fmt.Errorf("无法识别复制目标路径：%s", destDir)
	}
	destNative := destDir
	if destIsWsl && m.opts.ToNative != nil {
		n, err := m.opts.ToNative(sessionID, destDir)
		if err != nil {
			return nil, err
		}
		destNative = n
	}
	destReal, err := filepath.EvalSymlinks(destNative)
	if err != nil {
		destReal = destNative
	}
	joinLogical := func(elem ...string) string {
		if m.opts.LogicalJoin != nil {
			return m.opts.LogicalJoin(sessionID, elem...)
		}
		return filepath.Join(elem...)
	}
	attach := func(e *entry, nativeSrc, nativeDst string) {
		e.run = func(e *entry) error {
			return m.copyLocalFile(e, nativeSrc, nativeDst)
		}
	}

	created := []Task{}
	for _, src := range sources {
		sourceIsWsl := isWsl && strings.HasPrefix(src, "/")
		if isWsl && !sourceIsWsl && !filepath.IsAbs(src) {
			return nil, fmt.Errorf("无法识别复制来源路径：%s", src)
		}
		sourceNative := src
		if sourceIsWsl && m.opts.ToNative != nil {
			n, err := m.opts.ToNative(sessionID, src)
			if err != nil {
				return nil, err
			}
			sourceNative = n
		}
		st, err := os.Lstat(sourceNative)
		if err != nil || st.Mode()&os.ModeSymlink != 0 {
			continue
		}
		srcReal, err := filepath.EvalSymlinks(sourceNative)
		if err != nil {
			srcReal = sourceNative
		}
		if sameOrInside(srcReal, destReal) {
			return nil, fmt.Errorf("不能把「%s」复制到它自己里面", filepath.Base(sourceNative))
		}
		if st.Mode().IsRegular() {
			name := bumpCopyName(destNative, filepath.Base(sourceNative))
			e := m.createTask(sessionID, DirUpload, src, joinLogical(destDir, name), st.Size(), "", "")
			attach(e, sourceNative, filepath.Join(destNative, name))
			m.push(e)
			created = append(created, e.Task)
			continue
		}
		if st.IsDir() {
			rootName := bumpCopyName(destNative, filepath.Base(sourceNative))
			rootDst := filepath.Join(destNative, rootName)
			if err := os.MkdirAll(rootDst, 0o755); err != nil {
				return nil, err
			}
			files, err := walkLocalFiles(sourceNative, func() bool {
				m.mu.Lock()
				defer m.mu.Unlock()
				return m.gen != gen
			})
			if err != nil {
				return nil, err
			}
			for _, f := range files {
				m.mu.Lock()
				stale := m.gen != gen
				m.mu.Unlock()
				if stale {
					break
				}
				relParts := strings.Split(f.Rel, "/")
				dstParts := append([]string{rootDst}, relParts...)
				dst := filepath.Join(dstParts...)
				if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
					return nil, err
				}
				logicalSrc := f.Path
				if sourceIsWsl {
					logicalSrc = filepath.ToSlash(f.Path)
					if m.opts.LogicalJoin != nil {
						logicalSrc = joinLogical(src, toPosixRel(f.Rel))
					}
				}
				logParts := append([]string{destDir, rootName}, relParts...)
				logicalDst := joinLogical(logParts...)
				e := m.createTask(sessionID, DirUpload, logicalSrc, logicalDst, f.Size, rootName+"/"+f.Rel, "")
				attach(e, f.Path, dst)
				m.push(e)
				created = append(created, e.Task)
			}
		}
	}
	return created, nil
}

func (m *Manager) copyLocalFile(e *entry, src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	st, err := in.Stat()
	if err != nil {
		return err
	}
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	buf := make([]byte, 1024*1024)
	var written int64
	for {
		if e.cancelRequested.Load() {
			_ = out.Close()
			_ = os.Remove(dst)
			return errCanceled
		}
		n, rerr := in.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				_ = out.Close()
				return werr
			}
			written += int64(n)
			m.mu.Lock()
			e.Transferred = written
			m.mu.Unlock()
			m.emitThrottled()
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			_ = out.Close()
			return rerr
		}
	}
	if err := out.Close(); err != nil {
		return err
	}
	_ = os.Chtimes(dst, st.ModTime(), st.ModTime())
	_ = os.Chmod(dst, st.Mode().Perm())
	return nil
}

// copyLocalDir is used for local folder download-to-another-local-dir when
// the caller wants a single task instead of per-file entries (not used by the
// queue today; kept for completeness of the local API surface).
func copyLocalDir(src, dst string) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("source is not a directory")
	}
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		in, err := os.Open(p)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
		if err != nil {
			return err
		}
		_, err = io.Copy(out, in)
		if cerr := out.Close(); err == nil {
			err = cerr
		}
		return err
	})
}
