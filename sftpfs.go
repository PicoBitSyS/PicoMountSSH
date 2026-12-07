//go:build windows

package main

import (
	"errors"
	"io"
	"io/fs"
	"log"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/winfsp/cgofuse/fuse"
)

// sftpFS exposes a remote SFTP folder through WinFsp (FUSE API).
// Permissions are enforced by the server as the DSM user; locally every
// entry is reported as 0777 so all Windows users of the drive can use it.
type sftpFS struct {
	fuse.FileSystemBase
	cm   *connMgr
	root string

	hmu     sync.Mutex
	handles map[uint64]*handle
	nextFh  uint64

	cmu   sync.Mutex
	cache map[string]cachedStat

	onMounted func()
}

type cachedStat struct {
	st  fuse.Stat_t
	exp time.Time
}

type handle struct {
	mu    sync.Mutex
	path  string
	flags int // os.O_* flags, without create/trunc/excl
	f     *sftp.File
	r     *remote // connection the file was opened on
}

const attrTTL = 2 * time.Second

func newSFTPFS(cm *connMgr, root string) *sftpFS {
	return &sftpFS{
		cm:      cm,
		root:    path.Clean(root),
		handles: map[uint64]*handle{},
		nextFh:  1,
		cache:   map[string]cachedStat{},
	}
}

func (s *sftpFS) full(p string) string {
	return path.Join(s.root, path.Clean("/"+strings.ReplaceAll(p, `\`, "/")))
}

// recycleBinName is hidden and cannot be created: SFTP cannot keep the owner
// SID and Hidden/System attributes Explorer checks, so it reported the
// Recycle Bin as corrupted. Without it Explorer deletes permanently, as on a
// network drive.
const recycleBinName = "$RECYCLE.BIN"

func isRecycleBin(p string) bool {
	first, _, _ := strings.Cut(strings.TrimLeft(strings.ReplaceAll(p, `\`, "/"), "/"), "/")
	return strings.EqualFold(first, recycleBinName)
}

// errno maps Go/SFTP errors to negative FUSE error codes.
func errno(err error) int {
	switch {
	case err == nil:
		return 0
	case errors.Is(err, fs.ErrNotExist):
		return -fuse.ENOENT
	case errors.Is(err, fs.ErrPermission):
		return -fuse.EACCES
	case errors.Is(err, fs.ErrExist):
		return -fuse.EEXIST
	}
	var st *sftp.StatusError
	if errors.As(err, &st) {
		switch st.FxCode() {
		case sftp.ErrSSHFxNoSuchFile:
			return -fuse.ENOENT
		case sftp.ErrSSHFxPermissionDenied:
			return -fuse.EACCES
		case sftp.ErrSSHFxOpUnsupported:
			return -fuse.ENOSYS
		}
	}
	return -fuse.EIO
}

func fillStat(st *fuse.Stat_t, fi os.FileInfo) {
	*st = fuse.Stat_t{}
	if fi.IsDir() {
		st.Mode = fuse.S_IFDIR | 0o777
		st.Nlink = 2
	} else {
		st.Mode = fuse.S_IFREG | 0o777
		st.Nlink = 1
		st.Size = fi.Size()
	}
	mt := fuse.NewTimespec(fi.ModTime())
	st.Mtim, st.Ctim, st.Birthtim, st.Atim = mt, mt, mt, mt
	if fst, ok := fi.Sys().(*sftp.FileStat); ok && fst.Atime != 0 {
		st.Atim = fuse.NewTimespec(time.Unix(int64(fst.Atime), 0))
	}
	st.Blksize = 4096
	st.Blocks = (st.Size + 511) / 512
}

// --- attribute cache ---------------------------------------------------------

func (s *sftpFS) cacheGet(p string) (fuse.Stat_t, bool) {
	s.cmu.Lock()
	defer s.cmu.Unlock()
	c, ok := s.cache[p]
	if !ok || time.Now().After(c.exp) {
		return fuse.Stat_t{}, false
	}
	return c.st, true
}

func (s *sftpFS) cachePut(p string, st *fuse.Stat_t) {
	s.cmu.Lock()
	if len(s.cache) > 20000 {
		s.cache = map[string]cachedStat{}
	}
	s.cache[p] = cachedStat{st: *st, exp: time.Now().Add(attrTTL)}
	s.cmu.Unlock()
}

func (s *sftpFS) invalidate(paths ...string) {
	s.cmu.Lock()
	for _, p := range paths {
		delete(s.cache, p)
		// renames and rmdir of folders: drop everything below
		prefix := strings.TrimSuffix(p, "/") + "/"
		for k := range s.cache {
			if strings.HasPrefix(k, prefix) {
				delete(s.cache, k)
			}
		}
	}
	s.cmu.Unlock()
}

// --- lifecycle -------------------------------------------------------------

func (s *sftpFS) Init() {
	log.Printf("[OK] file system mounted, remote root %s", s.root)
	if s.onMounted != nil {
		s.onMounted()
	}
}

func (s *sftpFS) Destroy() {
	s.hmu.Lock()
	for fh, h := range s.handles {
		if h.f != nil {
			_ = h.f.Close()
		}
		delete(s.handles, fh)
	}
	s.hmu.Unlock()
	log.Printf("[OK] file system unmounted")
}

func (s *sftpFS) Statfs(_ string, st *fuse.Statfs_t) int {
	*st = fuse.Statfs_t{Bsize: 4096, Frsize: 4096, Blocks: 1 << 28, Bfree: 1 << 27, Bavail: 1 << 27,
		Files: 1 << 20, Ffree: 1 << 19, Favail: 1 << 19, Namemax: 255}
	r, err := s.cm.get()
	if err != nil {
		return 0 // report nominal sizes while offline
	}
	if v, err := r.sftp.StatVFS(s.root); err == nil && v.Blocks > 0 {
		fr := v.Frsize
		if fr == 0 {
			fr = v.Bsize
		}
		*st = fuse.Statfs_t{Bsize: v.Bsize, Frsize: fr, Blocks: v.Blocks, Bfree: v.Bfree,
			Bavail: v.Bavail, Files: v.Files, Ffree: v.Ffree, Favail: v.Favail, Namemax: 255}
	}
	return 0
}

// --- metadata --------------------------------------------------------------

func (s *sftpFS) Getattr(p string, st *fuse.Stat_t, fh uint64) int {
	if isRecycleBin(p) {
		return -fuse.ENOENT
	}
	if c, ok := s.cacheGet(p); ok {
		*st = c
		return 0
	}
	var fi os.FileInfo
	err := s.cm.do(func(c *sftp.Client) error {
		var e error
		fi, e = c.Stat(s.full(p))
		return e
	})
	if err != nil {
		return errno(err)
	}
	fillStat(st, fi)
	s.cachePut(p, st)
	return 0
}

func (s *sftpFS) Opendir(p string) (int, uint64) {
	var st fuse.Stat_t
	if rc := s.Getattr(p, &st, ^uint64(0)); rc != 0 {
		return rc, ^uint64(0)
	}
	if st.Mode&fuse.S_IFMT != fuse.S_IFDIR {
		return -fuse.ENOTDIR, ^uint64(0)
	}
	return 0, 0
}

func (s *sftpFS) Readdir(p string, fill func(name string, stat *fuse.Stat_t, ofst int64) bool, _ int64, _ uint64) int {
	var entries []os.FileInfo
	full := s.full(p)
	err := s.cm.do(func(c *sftp.Client) error {
		var e error
		entries, e = c.ReadDir(full)
		if e != nil {
			return e
		}
		// resolve symlinks so they appear as their targets
		for i, fi := range entries {
			if fi.Mode()&os.ModeSymlink != 0 {
				if t, e := c.Stat(path.Join(full, fi.Name())); e == nil {
					entries[i] = renamedInfo{t, fi.Name()}
				}
			}
		}
		return nil
	})
	if err != nil {
		return errno(err)
	}
	fill(".", nil, 0)
	fill("..", nil, 0)
	for _, fi := range entries {
		if isRecycleBin(path.Join(p, fi.Name())) {
			continue
		}
		var st fuse.Stat_t
		fillStat(&st, fi)
		s.cachePut(path.Join(p, fi.Name()), &st)
		if !fill(fi.Name(), &st, 0) {
			break
		}
	}
	return 0
}

type renamedInfo struct {
	os.FileInfo
	name string
}

func (r renamedInfo) Name() string { return r.name }

func (s *sftpFS) Releasedir(string, uint64) int { return 0 }

func (s *sftpFS) Mkdir(p string, _ uint32) int {
	if isRecycleBin(p) {
		return -fuse.EACCES
	}
	s.invalidate(p)
	return errno(s.cm.do(func(c *sftp.Client) error { return c.Mkdir(s.full(p)) }))
}

func (s *sftpFS) Rmdir(p string) int {
	if isRecycleBin(p) {
		return -fuse.ENOENT
	}
	s.invalidate(p)
	return errno(s.cm.do(func(c *sftp.Client) error { return c.RemoveDirectory(s.full(p)) }))
}

func (s *sftpFS) Unlink(p string) int {
	if isRecycleBin(p) {
		return -fuse.ENOENT
	}
	s.invalidate(p)
	return errno(s.cm.do(func(c *sftp.Client) error { return c.Remove(s.full(p)) }))
}

func (s *sftpFS) Rename(oldp, newp string) int {
	if isRecycleBin(oldp) {
		return -fuse.ENOENT
	}
	if isRecycleBin(newp) {
		return -fuse.EACCES
	}
	s.invalidate(oldp, newp)
	return errno(s.cm.do(func(c *sftp.Client) error {
		err := c.PosixRename(s.full(oldp), s.full(newp))
		if err == nil || isConnErr(err) {
			return err
		}
		// server without posix-rename: emulate replace
		if _, e := c.Stat(s.full(newp)); e == nil {
			_ = c.Remove(s.full(newp))
		}
		return c.Rename(s.full(oldp), s.full(newp))
	}))
}

func (s *sftpFS) Truncate(p string, size int64, fh uint64) int {
	s.invalidate(p)
	if h := s.getHandle(fh); h != nil {
		return errno(s.withFile(h, func(f *sftp.File) error { return f.Truncate(size) }))
	}
	return errno(s.cm.do(func(c *sftp.Client) error { return c.Truncate(s.full(p), size) }))
}

func (s *sftpFS) Utimens(p string, tmsp []fuse.Timespec) int {
	if len(tmsp) < 2 {
		return 0
	}
	s.invalidate(p)
	at, mt := tmsp[0].Time(), tmsp[1].Time()
	err := s.cm.do(func(c *sftp.Client) error { return c.Chtimes(s.full(p), at, mt) })
	if errno(err) == -fuse.EACCES || errno(err) == -fuse.ENOSYS {
		return 0 // timestamps are best effort
	}
	return errno(err)
}

// Unix permissions and owners stay as the server has them.
func (s *sftpFS) Chmod(string, uint32) int         { return 0 }
func (s *sftpFS) Chown(string, uint32, uint32) int { return 0 }
func (s *sftpFS) Access(string, uint32) int        { return 0 }

// --- files -----------------------------------------------------------------

func osFlags(fl int) int {
	var f int
	switch fl & fuse.O_ACCMODE {
	case fuse.O_WRONLY:
		f = os.O_WRONLY
	case fuse.O_RDWR:
		f = os.O_RDWR
	default:
		f = os.O_RDONLY
	}
	if fl&fuse.O_APPEND != 0 {
		f |= os.O_APPEND
	}
	if fl&fuse.O_CREAT != 0 {
		f |= os.O_CREATE
	}
	if fl&fuse.O_EXCL != 0 {
		f |= os.O_EXCL
	}
	if fl&fuse.O_TRUNC != 0 {
		f |= os.O_TRUNC
	}
	return f
}

func (s *sftpFS) open(p string, flags int) (int, uint64) {
	if isRecycleBin(p) {
		if flags&os.O_CREATE != 0 {
			return -fuse.EACCES, ^uint64(0)
		}
		return -fuse.ENOENT, ^uint64(0)
	}
	if flags&(os.O_CREATE|os.O_TRUNC) != 0 {
		s.invalidate(p)
	}
	r, err := s.cm.get()
	if err != nil {
		return -fuse.EIO, ^uint64(0)
	}
	f, err := r.sftp.OpenFile(s.full(p), flags)
	if transportErr(err) {
		s.cm.drop(r, err)
		if r, err = s.cm.get(); err == nil {
			f, err = r.sftp.OpenFile(s.full(p), flags)
		}
	}
	if err != nil {
		return errno(err), ^uint64(0)
	}
	h := &handle{path: p, flags: flags &^ (os.O_CREATE | os.O_TRUNC | os.O_EXCL), f: f, r: r}
	s.hmu.Lock()
	fh := s.nextFh
	s.nextFh++
	s.handles[fh] = h
	s.hmu.Unlock()
	return 0, fh
}

func (s *sftpFS) Create(p string, flags int, _ uint32) (int, uint64) {
	return s.open(p, osFlags(flags)|os.O_CREATE)
}

func (s *sftpFS) Open(p string, flags int) (int, uint64) {
	return s.open(p, osFlags(flags))
}

func (s *sftpFS) getHandle(fh uint64) *handle {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	return s.handles[fh]
}

// withFile runs fn on the handle's file, reopening it once on a new
// connection if the old one died. fn must turn a legitimate io.EOF into nil.
func (s *sftpFS) withFile(h *handle, fn func(f *sftp.File) error) error {
	h.mu.Lock()
	f, old := h.f, h.r
	h.mu.Unlock()
	if f != nil {
		err := fn(f)
		if !transportErr(err) {
			return err
		}
		s.cm.drop(old, err)
	}
	r, err := s.cm.get()
	if err != nil {
		return err
	}
	h.mu.Lock()
	if h.r == old || h.f == nil { // nobody reopened it yet
		nf, err := r.sftp.OpenFile(s.full(h.path), h.flags)
		if err != nil {
			h.mu.Unlock()
			if transportErr(err) {
				s.cm.drop(r, err)
			}
			return err
		}
		h.f, h.r = nf, r
		log.Printf("[INFO] reopened %s after reconnect", h.path)
	}
	f, cur := h.f, h.r
	h.mu.Unlock()
	err = fn(f)
	if transportErr(err) {
		s.cm.drop(cur, err)
	}
	return err
}

func (s *sftpFS) Read(p string, buff []byte, ofst int64, fh uint64) int {
	h := s.getHandle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	n := 0
	err := s.withFile(h, func(f *sftp.File) error {
		var e error
		n, e = f.ReadAt(buff, ofst)
		if errors.Is(e, io.EOF) && !isConnErr(e) {
			// a short read is end of file; an empty one may be a dead link
			h.mu.Lock()
			r := h.r
			h.mu.Unlock()
			if n > 0 || r == nil || !r.isDead(100*time.Millisecond) {
				e = nil
			}
		}
		return e
	})
	if err != nil {
		return errno(err)
	}
	return n
}

func (s *sftpFS) Write(p string, buff []byte, ofst int64, fh uint64) int {
	h := s.getHandle(fh)
	if h == nil {
		return -fuse.EBADF
	}
	s.invalidate(p)
	n := 0
	err := s.withFile(h, func(f *sftp.File) error {
		var e error
		n, e = f.WriteAt(buff, ofst)
		return e
	})
	if err != nil {
		return errno(err)
	}
	return n
}

func (s *sftpFS) Flush(string, uint64) int { return 0 }

func (s *sftpFS) Fsync(_ string, _ bool, fh uint64) int {
	if h := s.getHandle(fh); h != nil {
		h.mu.Lock()
		f := h.f
		h.mu.Unlock()
		if f != nil {
			_ = f.Sync() // fsync@openssh.com is optional on the server
		}
	}
	return 0
}

func (s *sftpFS) Release(p string, fh uint64) int {
	s.hmu.Lock()
	h := s.handles[fh]
	delete(s.handles, fh)
	s.hmu.Unlock()
	if h == nil {
		return 0
	}
	s.invalidate(p)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.f != nil {
		if err := h.f.Close(); err != nil && !transportErr(err) {
			return errno(err)
		}
	}
	return 0
}
