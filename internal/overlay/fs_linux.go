//go:build linux

/*
Copyright 2026 scclabs.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package overlay

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// This file is the single directory engine used by reset, sweep, inspect, and
// emptiness checks. It streams linux_dirent64 records from getdents64 into a
// fixed 32 KiB buffer (no per-directory name slices), trusts d_type to avoid
// fstatat on the hot path, and walks arbitrarily deep trees with a bounded
// window of open file descriptors: ancestors evicted from the window are
// re-opened through ".." and verified by (dev, ino), so time stays O(entries)
// and open FDs stay O(1) for any depth.

const (
	resolveBeneathNoSymlink = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS
	direntBufSize           = 32 << 10
	fdWindow                = 32
	budgetCheckEvery        = 256
)

// errCleanupBudget reports that a bounded removal stopped at its deadline.
var errCleanupBudget = errors.New("cleanup budget exhausted")

var tmpSeq atomic.Uint64

// forEachDirent streams the entries of dirFD (excluding "." and "..") starting
// at offset start. fn receives each entry's name, d_type, and the offset of the
// following entry; returning stop=true ends the scan after that entry.
func forEachDirent(dirFD int, buf []byte, start int64, fn func(name string, typ uint8, next int64) (stop bool, err error)) error {
	if _, err := unix.Seek(dirFD, start, io.SeekStart); err != nil {
		return err
	}
	for {
		n, err := unix.Getdents(dirFD, buf)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n <= 0 {
			return nil
		}
		for rec := buf[:n]; len(rec) >= 19; {
			reclen := int(binary.NativeEndian.Uint16(rec[16:18]))
			if reclen < 19 || reclen > len(rec) {
				return fmt.Errorf("malformed dirent record (reclen %d)", reclen)
			}
			next := int64(binary.NativeEndian.Uint64(rec[8:16]))
			typ := rec[18]
			nameBytes := rec[19:reclen]
			for i, c := range nameBytes {
				if c == 0 {
					nameBytes = nameBytes[:i]
					break
				}
			}
			rec = rec[reclen:]
			if isDotOrDotDot(nameBytes) {
				continue
			}
			stop, err := fn(string(nameBytes), typ, next)
			if err != nil || stop {
				return err
			}
		}
	}
}

func isDotOrDotDot(name []byte) bool {
	return (len(name) == 1 && name[0] == '.') || (len(name) == 2 && name[0] == '.' && name[1] == '.')
}

// dirIsEmptyAt reports whether parentFD/name is an empty directory (a missing
// directory counts as empty). It reads at most one getdents64 batch.
func dirIsEmptyAt(parentFD int, name string) (bool, error) {
	fd, err := openRealDirAt(parentFD, name)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() { _ = unix.Close(fd) }()
	var buf [1024]byte
	empty := true
	err = forEachDirent(fd, buf[:], 0, func(string, uint8, int64) (bool, error) {
		empty = false
		return true, nil
	})
	if err != nil {
		return false, fmt.Errorf("read %s: %w", name, err)
	}
	return empty, nil
}

func openRealDirAt(parentFD int, name string) (int, error) {
	return unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
}

// ensureRealDirAt opens parentFD/name as a real directory, creating it with
// mode when missing. When mode is narrower than an existing directory's
// permissions and tighten is set, the existing directory is chmod-ed to mode.
func ensureRealDirAt(parentFD int, name string, mode uint32, tighten bool) (int, error) {
	fd, err := openRealDirAt(parentFD, name)
	if errors.Is(err, unix.ENOENT) {
		if mkErr := unix.Mkdirat(parentFD, name, mode); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			return -1, mkErr
		}
		fd, err = openRealDirAt(parentFD, name)
	}
	if err != nil {
		return -1, err
	}
	if tighten {
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			_ = unix.Close(fd)
			return -1, err
		}
		if st.Mode&0o7777 != mode {
			if err := unix.Fchmod(fd, mode); err != nil {
				_ = unix.Close(fd)
				return -1, err
			}
		}
	}
	return fd, nil
}

// openDirForWalk opens parentFD/name as a directory without following
// symlinks. If permissions deny access (possible when not running with
// CAP_DAC_OVERRIDE), the directory itself is chmod-ed to 0700 through its
// O_PATH descriptor and re-opened.
func openDirForWalk(parentFD int, name string) (int, error) {
	fd, err := openRealDirAt(parentFD, name)
	if !errors.Is(err, unix.EACCES) {
		return fd, err
	}
	pathFD, perr := unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if perr != nil {
		return -1, err
	}
	cerr := unix.Fchmodat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(pathFD), 0o700, 0)
	_ = unix.Close(pathFD)
	if cerr != nil {
		return -1, err
	}
	return openRealDirAt(parentFD, name)
}

// walkFrame is one directory on the DFS stack.
type walkFrame struct {
	fd     int // -1 when evicted from the FD window
	dev    uint64
	ino    uint64
	name   string // entry name within the parent frame
	cookie int64  // resume offset for single-pass walks
}

// treeWalker maintains a DFS stack whose open descriptors form a contiguous
// suffix of at most fdWindow frames.
type treeWalker struct {
	buf   []byte
	stack []walkFrame
	open  int
}

func newTreeWalker() *treeWalker {
	return &treeWalker{buf: make([]byte, direntBufSize)}
}

func (w *treeWalker) push(fd int, name string) error {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return err
	}
	w.stack = append(w.stack, walkFrame{fd: fd, dev: uint64(st.Dev), ino: st.Ino, name: name}) //nolint:unconvert
	w.open++
	if w.open > fdWindow {
		evict := &w.stack[len(w.stack)-w.open]
		_ = unix.Close(evict.fd)
		evict.fd = -1
		w.open--
	}
	return nil
}

// parentOfTop returns an open descriptor for the frame below the top,
// re-opening it through ".." from the top frame when it was evicted.
func (w *treeWalker) parentOfTop() (int, error) {
	parent := &w.stack[len(w.stack)-2]
	if parent.fd >= 0 {
		return parent.fd, nil
	}
	top := w.stack[len(w.stack)-1]
	fd, err := unix.Openat(top.fd, "..", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("reopen parent of %s: %w", top.name, err)
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil || uint64(st.Dev) != parent.dev || st.Ino != parent.ino { //nolint:unconvert
		_ = unix.Close(fd)
		return -1, fmt.Errorf("directory tree changed concurrently above %s", top.name)
	}
	parent.fd = fd
	w.open++
	return fd, nil
}

// pop closes the top frame.
func (w *treeWalker) pop() {
	top := w.stack[len(w.stack)-1]
	if top.fd >= 0 {
		_ = unix.Close(top.fd)
		w.open--
	}
	w.stack = w.stack[:len(w.stack)-1]
}

func (w *treeWalker) closeAll() {
	for len(w.stack) > 0 {
		w.pop()
	}
}

// removeTreeAt removes parentFD/name and everything beneath it without
// following symlinks. A non-zero deadline bounds the work; when it passes the
// function returns errCleanupBudget and leaves the remainder in place.
func removeTreeAt(parentFD int, name string, deadline time.Time) error {
	fd, err := openDirForWalk(parentFD, name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil
	case errors.Is(err, unix.ENOTDIR), errors.Is(err, unix.ELOOP):
		return ignoreENOENT(unix.Unlinkat(parentFD, name, 0))
	case err != nil:
		return err
	}
	w := newTreeWalker()
	defer w.closeAll()
	if err := w.push(fd, name); err != nil {
		return err
	}
	var ops int
	for len(w.stack) > 0 {
		top := &w.stack[len(w.stack)-1]
		descended := false
		entries := 0
		// Always rescan from offset 0: entries removed during the previous
		// pass are gone, and rescanning avoids offset drift on filesystems
		// whose directory offsets shift on unlink.
		err := forEachDirent(top.fd, w.buf, 0, func(entry string, typ uint8, _ int64) (bool, error) {
			entries++
			ops++
			if ops%budgetCheckEvery == 0 && !deadline.IsZero() && time.Now().After(deadline) {
				return true, errCleanupBudget
			}
			if typ != unix.DT_DIR {
				err := unlinkFileAt(top.fd, entry)
				if !errors.Is(err, unix.EISDIR) {
					return false, err
				}
			}
			childFD, err := openDirForWalk(top.fd, entry)
			if errors.Is(err, unix.ENOENT) {
				return false, nil
			}
			if errors.Is(err, unix.ENOTDIR) || errors.Is(err, unix.ELOOP) {
				return false, unlinkFileAt(top.fd, entry)
			}
			if err != nil {
				return true, err
			}
			descended = true
			return true, w.push(childFD, entry)
		})
		if err != nil {
			return err
		}
		if descended || entries > 0 {
			continue
		}
		// Top directory is empty: remove it from its parent.
		var pfd int
		if len(w.stack) == 1 {
			pfd = parentFD
		} else if pfd, err = w.parentOfTop(); err != nil {
			return err
		}
		dirName := top.name
		w.pop()
		if err := rmdirAt(pfd, dirName); err != nil {
			return err
		}
	}
	return nil
}

func unlinkFileAt(dirFD int, name string) error {
	err := unix.Unlinkat(dirFD, name, 0)
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		if unix.Fchmod(dirFD, 0o700) == nil {
			err = unix.Unlinkat(dirFD, name, 0)
		}
	}
	return ignoreENOENT(err)
}

func rmdirAt(dirFD int, name string) error {
	err := unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR)
	if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
		if unix.Fchmod(dirFD, 0o700) == nil {
			err = unix.Unlinkat(dirFD, name, unix.AT_REMOVEDIR)
		}
	}
	return ignoreENOENT(err)
}

func ignoreENOENT(err error) error {
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	return err
}

// walkTreeAt performs a read-only, single-pass DFS beneath rootFD. visit is
// called for every entry with its parent directory descriptor; for
// directories, enter is then called with the opened child descriptor before
// descending. Directory resume offsets use d_off cookies, so evicted frames
// continue exactly where they stopped after being re-opened.
func walkTreeAt(rootFD int, visit func(dirFD int, name string, typ uint8) error, enter func(dirFD int) error) error {
	fd, err := openRealDirAt(rootFD, ".")
	if err != nil {
		return err
	}
	w := newTreeWalker()
	defer w.closeAll()
	if err := w.push(fd, "."); err != nil {
		return err
	}
	for len(w.stack) > 0 {
		idx := len(w.stack) - 1
		top := &w.stack[idx]
		descended := false
		err := forEachDirent(top.fd, w.buf, top.cookie, func(entry string, typ uint8, next int64) (bool, error) {
			w.stack[idx].cookie = next
			if typ == unix.DT_UNKNOWN {
				var st unix.Stat_t
				if err := unix.Fstatat(w.stack[idx].fd, entry, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
					return false, ignoreENOENT(err)
				}
				typ = modeToDT(st.Mode)
			}
			if err := visit(w.stack[idx].fd, entry, typ); err != nil {
				return true, err
			}
			if typ != unix.DT_DIR {
				return false, nil
			}
			childFD, err := openRealDirAt(w.stack[idx].fd, entry)
			if errors.Is(err, unix.ENOENT) {
				return false, nil
			}
			if err != nil {
				return true, fmt.Errorf("open %s: %w", entry, err)
			}
			if err := enter(childFD); err != nil {
				_ = unix.Close(childFD)
				return true, err
			}
			descended = true
			return true, w.push(childFD, entry)
		})
		if err != nil {
			return err
		}
		if descended {
			continue
		}
		if len(w.stack) > 1 {
			if _, err := w.parentOfTop(); err != nil {
				return err
			}
		}
		w.pop()
	}
	return nil
}

func modeToDT(mode uint32) uint8 {
	switch mode & unix.S_IFMT {
	case unix.S_IFDIR:
		return unix.DT_DIR
	case unix.S_IFREG:
		return unix.DT_REG
	case unix.S_IFLNK:
		return unix.DT_LNK
	case unix.S_IFCHR:
		return unix.DT_CHR
	case unix.S_IFBLK:
		return unix.DT_BLK
	case unix.S_IFIFO:
		return unix.DT_FIFO
	case unix.S_IFSOCK:
		return unix.DT_SOCK
	}
	return unix.DT_UNKNOWN
}

// writeAtomicFileAt durably replaces dirFD/name with data via an O_EXCL
// temporary file, fsync, renameat, and a directory fsync.
func writeAtomicFileAt(dirFD int, name string, data []byte, mode uint32) error {
	tmpName := "." + name + "." + strconv.Itoa(os.Getpid()) + "." + strconv.FormatUint(tmpSeq.Add(1), 10) + ".tmp"
	fd, err := unix.Openat2(dirFD, tmpName, &unix.OpenHow{
		Flags:   unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC,
		Mode:    uint64(mode),
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return fmt.Errorf("create %s: %w", tmpName, err)
	}
	err = writeAllFD(fd, data)
	if err == nil {
		err = unix.Fsync(fd)
	}
	if cerr := unix.Close(fd); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(dirFD, tmpName, dirFD, name)
	}
	if err != nil {
		_ = unix.Unlinkat(dirFD, tmpName, 0)
		return fmt.Errorf("write %s: %w", name, err)
	}
	if err := unix.Fsync(dirFD); err != nil && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("fsync directory of %s: %w", name, err)
	}
	return nil
}

func writeAllFD(fd int, data []byte) error {
	for len(data) > 0 {
		n, err := unix.Write(fd, data)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

// readFileAt reads at most limit bytes from dirFD/name without following
// symlinks. It opens with O_NONBLOCK and verifies the target is a regular file
// so a planted FIFO or device node can never block the hook.
func readFileAt(dirFD int, name string, limit int64) ([]byte, error) {
	fd, err := unix.Openat2(dirFD, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return nil, err
	}
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("%s is not a regular file", name)
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = f.Close() }()
	return io.ReadAll(io.LimitReader(f, limit))
}

func flockEx(fd int) error {
	for {
		err := unix.Flock(fd, unix.LOCK_EX)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}
