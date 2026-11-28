package vfs

import (
	"context"
	"fmt"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
	"time"
)

type Share interface {
	Name() string
	Backend() Backend
}

type DiskShare struct {
	name    string
	backend Backend
}

func NewDiskShare(name string, backend Backend) DiskShare {
	return DiskShare{name: name, backend: backend}
}

func (s DiskShare) Name() string     { return s.name }
func (s DiskShare) Backend() Backend { return s.backend }

const (
	DispositionSupersede   uint32 = 0x00000000
	DispositionOpen        uint32 = 0x00000001
	DispositionCreate      uint32 = 0x00000002
	DispositionOpenIf      uint32 = 0x00000003
	DispositionOverwrite   uint32 = 0x00000004
	DispositionOverwriteIf uint32 = 0x00000005
)

type OpenOptions struct {
	Path        string
	Disposition uint32
	CreateDir   bool
	Append      bool
}

type FileInfo struct {
	Name         string
	Size         int64
	IsDir        bool
	Attributes   uint32
	CreationTime time.Time
	LastAccess   time.Time
	LastWrite    time.Time
	ChangeTime   time.Time
}

type Handle interface {
	Read(ctx context.Context, offset int64, p []byte) (int, error)
	Write(ctx context.Context, offset int64, p []byte) (int, error)
	Close(ctx context.Context) error
	Stat(ctx context.Context) (FileInfo, error)
	Enumerate(ctx context.Context, pattern string) iter.Seq2[FileInfo, error]
}

type Backend interface {
	Open(ctx context.Context, opts OpenOptions) (Handle, error)
}

type Remover interface {
	Remove(ctx context.Context, path string) error
}

type SetInfoer interface {
	SetInfo(ctx context.Context, info *SetInfoRequest) error
}

type SetInfoRequest struct {
	CreationTime   *time.Time
	LastAccessTime *time.Time
	LastWriteTime  *time.Time
	ChangeTime     *time.Time
	Attributes     *uint32
	EndOfFile      *int64
}

type Renamer interface {
	Rename(ctx context.Context, newPath string, replaceIfExists bool) error
}

type Mkdirer interface {
	Mkdir(ctx context.Context, path string) error
}

type Copier interface {
	CopyChunk(ctx context.Context, srcPath string, srcOffset, dstOffset, length int64) error
}

type PipeProcessor interface {
	ProcessPipe(ctx context.Context, input []byte) []byte
}

type LocalBackend struct {
	root   *os.Root
	closed atomic.Bool
}

func NewLocalBackend(root string) (*LocalBackend, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	return &LocalBackend{root: dir}, nil
}

func (b *LocalBackend) Close() error {
	b.closed.Store(true)
	return b.root.Close()
}

func relativePath(name string, allowRoot bool) (string, error) {
	name = strings.ReplaceAll(name, "\\", "/")
	if name == "" || name == "." {
		if allowRoot {
			return ".", nil
		}
		return "", fs.ErrPermission
	}
	if strings.HasPrefix(name, "/") || strings.Contains(name, ":") || !fs.ValidPath(name) {
		return "", fs.ErrInvalid
	}
	return filepath.FromSlash(name), nil
}

func (b *LocalBackend) Remove(_ context.Context, name string) error {
	p, err := relativePath(name, false)
	if err != nil {
		return err
	}
	return b.root.Remove(p)
}

func (b *LocalBackend) Mkdir(_ context.Context, name string) error {
	p, err := relativePath(name, false)
	if err != nil {
		return err
	}
	return b.root.MkdirAll(p, 0o755)
}

func (b *LocalBackend) CopyChunk(_ context.Context, srcPath string, srcOffset, dstOffset, length int64) error {
	p, err := relativePath(srcPath, false)
	if err != nil {
		return err
	}
	src, err := b.root.Open(p)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	dst, err := b.root.OpenFile(p, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer func() { _ = dst.Close() }()
	var buf [65536]byte
	remaining := length
	for remaining > 0 {
		chunk := buf[:]
		if remaining < int64(len(buf)) {
			chunk = buf[:remaining]
		}
		nr, re := src.ReadAt(chunk, srcOffset)
		if nr > 0 {
			_, we := dst.WriteAt(chunk[:nr], dstOffset)
			if we != nil {
				return we
			}
			srcOffset += int64(nr)
			dstOffset += int64(nr)
			remaining -= int64(nr)
		}
		if re != nil {
			return re
		}
		if nr == 0 {
			break
		}
	}
	return nil
}

func (b *LocalBackend) Open(_ context.Context, opts OpenOptions) (Handle, error) {
	p, err := relativePath(opts.Path, true)
	if err != nil {
		return nil, err
	}
	flags := getFlags(opts.Disposition, opts.Append)
	if opts.CreateDir {
		switch opts.Disposition {
		case DispositionCreate, DispositionOpenIf:
			err := b.root.Mkdir(p, 0o755)
			if err != nil && !(opts.Disposition == DispositionOpenIf && os.IsExist(err)) {
				return nil, err
			}
		}
		flags = os.O_RDONLY | syscall.O_DIRECTORY
	} else if fi, err := b.root.Stat(p); err == nil && fi.IsDir() {
		flags = os.O_RDONLY | syscall.O_DIRECTORY
	}
	f, err := b.root.OpenFile(p, flags|syscall.O_NONBLOCK, 0o644)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil || (!fi.IsDir() && !fi.Mode().IsRegular()) {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, fs.ErrPermission
	}
	return &localHandle{f: f, backend: b, path: p, name: filepath.Base(p)}, nil
}

func getFlags(disp uint32, appendFile bool) int {
	switch disp {
	case DispositionCreate:
		return os.O_CREATE | os.O_EXCL | os.O_RDWR
	case DispositionOverwrite:
		return os.O_TRUNC | os.O_RDWR
	case DispositionSupersede, DispositionOverwriteIf:
		return os.O_CREATE | os.O_TRUNC | os.O_RDWR
	case DispositionOpenIf:
		return os.O_CREATE | os.O_RDWR
	default:
		if appendFile {
			return os.O_APPEND | os.O_CREATE | os.O_RDWR
		}
		return os.O_RDWR
	}
}

type localHandle struct {
	f       *os.File
	backend *LocalBackend
	path    string
	name    string
}

func (h *localHandle) Read(_ context.Context, offset int64, p []byte) (int, error) {
	if h.backend.closed.Load() {
		return 0, os.ErrClosed
	}
	return h.f.ReadAt(p, offset)
}

func (h *localHandle) Write(_ context.Context, offset int64, p []byte) (int, error) {
	if h.backend.closed.Load() {
		return 0, os.ErrClosed
	}
	return h.f.WriteAt(p, offset)
}

func (h *localHandle) Close(_ context.Context) error { return h.f.Close() }

func (h *localHandle) Stat(_ context.Context) (FileInfo, error) {
	if h.backend.closed.Load() {
		return FileInfo{}, os.ErrClosed
	}
	fi, err := h.f.Stat()
	if err != nil {
		return FileInfo{}, err
	}
	return statToFileInfo(h.name, fi), nil
}

func (h *localHandle) SetInfo(_ context.Context, req *SetInfoRequest) error {
	if h.backend.closed.Load() {
		return os.ErrClosed
	}
	if req.EndOfFile != nil {
		if err := h.f.Truncate(*req.EndOfFile); err != nil {
			return err
		}
	}
	if req.CreationTime != nil || req.LastAccessTime != nil || req.LastWriteTime != nil {
		atime := time.Now()
		mtime := time.Now()
		if fi, err := h.f.Stat(); err == nil {
			atime = accessTime(fi)
			mtime = fi.ModTime()
		}
		if req.LastAccessTime != nil {
			atime = *req.LastAccessTime
		}
		if req.LastWriteTime != nil {
			mtime = *req.LastWriteTime
		}
		if err := syscall.Futimes(int(h.f.Fd()), []syscall.Timeval{syscall.NsecToTimeval(atime.UnixNano()), syscall.NsecToTimeval(mtime.UnixNano())}); err != nil {
			return err
		}
	}
	if req.Attributes != nil && *req.Attributes&0x01 != 0 {
		fi, err := h.f.Stat()
		if err != nil {
			return err
		}
		if err := h.f.Chmod(fi.Mode().Perm() &^ 0o222); err != nil {
			return err
		}
	}
	return nil
}

func (h *localHandle) Rename(_ context.Context, newPath string, replaceIfExists bool) error {
	p, err := relativePath(newPath, false)
	if err != nil {
		return err
	}
	if h.path == "." {
		return fs.ErrPermission
	}
	root := h.backend.root
	if replaceIfExists {
		err = root.Rename(h.path, p)
	} else {
		var sourceDir, targetDir *os.File
		sourceDir, err = root.Open(filepath.Dir(h.path))
		if err != nil {
			return err
		}
		defer sourceDir.Close()
		targetDir, err = root.Open(filepath.Dir(p))
		if err != nil {
			return err
		}
		defer targetDir.Close()
		err = unix.Renameat2(int(sourceDir.Fd()), filepath.Base(h.path), int(targetDir.Fd()), filepath.Base(p), unix.RENAME_NOREPLACE)
	}
	if err != nil {
		return err
	}
	h.path, h.name = p, filepath.Base(p)
	return nil
}

func (h *localHandle) Enumerate(_ context.Context, pattern string) iter.Seq2[FileInfo, error] {
	return func(yield func(FileInfo, error) bool) {
		if h.backend.closed.Load() {
			yield(FileInfo{}, os.ErrClosed)
			return
		}
		_, err := h.f.Seek(0, 0)
		if err != nil {
			yield(FileInfo{}, err)
			return
		}
		entries, err := h.f.ReadDir(-1)
		if err != nil {
			yield(FileInfo{}, err)
			return
		}
		for _, e := range entries {
			if pattern != "" {
				matched, err := filepath.Match(pattern, e.Name())
				if err != nil {
					yield(FileInfo{}, fmt.Errorf("vfs: bad search pattern %q: %w", pattern, err))
					return
				}
				if !matched {
					continue
				}
			}
			fi, err := e.Info()
			if err != nil {
				continue
			}
			if !yield(statToFileInfo(e.Name(), fi), nil) {
				return
			}
		}
	}
}

func accessTime(fi fs.FileInfo) time.Time {
	return fi.ModTime()
}

func statToFileInfo(name string, fi fs.FileInfo) FileInfo {
	now := time.Now()
	return FileInfo{
		Name:         name,
		Size:         fi.Size(),
		IsDir:        fi.IsDir(),
		CreationTime: fi.ModTime(),
		LastAccess:   fi.ModTime(),
		LastWrite:    fi.ModTime(),
		ChangeTime:   now,
	}
}
