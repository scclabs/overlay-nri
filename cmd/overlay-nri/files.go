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

package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The daemon runs with CAP_DAC_OVERRIDE, so every file it creates, replaces,
// or probes is accessed relative to a directory descriptor with O_NOFOLLOW on
// the final component: a planted symlink can never redirect a write or make a
// probe report on a different file.

const hookTmpPrefix = ".overlay-nri-"

// openDirNoFollow opens dir (creating it with mode 0755 when create is set)
// and refuses a symlink as the final component.
func openDirNoFollow(dir string, create bool) (int, error) {
	if create {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return -1, err
		}
	}
	return unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
}

func flockRetry(fd, how int) error {
	for {
		err := unix.Flock(fd, how)
		if !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

// writeFileAtomic durably replaces path with data (mode 0600) through an
// O_EXCL temporary file and renameat inside the parent directory descriptor.
func writeFileAtomic(path string, data []byte) error {
	dirFD, err := openDirNoFollow(filepath.Dir(path), true)
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(dirFD) }()
	return writeFileAtomicAt(dirFD, filepath.Base(path), bytes.NewReader(data), 0o600)
}

func writeFileAtomicAt(dirFD int, name string, data io.Reader, mode uint32) error {
	tmp := hookTmpPrefix + strconv.Itoa(os.Getpid()) + "." + name + ".tmp"
	_ = unix.Unlinkat(dirFD, tmp, 0)
	fd, err := unix.Openat(dirFD, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, mode)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	f := os.NewFile(uintptr(fd), tmp)
	_, err = io.Copy(f, data)
	if err == nil {
		err = f.Chmod(os.FileMode(mode))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = unix.Renameat(dirFD, tmp, dirFD, name)
	}
	if err != nil {
		_ = unix.Unlinkat(dirFD, tmp, 0)
		return fmt.Errorf("replace %s: %w", name, err)
	}
	_ = unix.Fsync(dirFD)
	return nil
}

// removeFileNoFollow unlinks path without following a symlinked final component.
func removeFileNoFollow(path string) {
	dirFD, err := openDirNoFollow(filepath.Dir(path), false)
	if err != nil {
		return
	}
	_ = unix.Unlinkat(dirFD, filepath.Base(path), 0)
	_ = unix.Close(dirFD)
}

// lstatRegular verifies path is a regular file (not a symlink).
func lstatRegular(path, what string) (os.FileInfo, error) {
	fi, err := os.Lstat(path)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file: %s (mode=%s)", what, path, fi.Mode())
	}
	return fi, nil
}

// installSelf atomically installs the running binary at dst so runc on the
// host can execute it as an OCI hook across DaemonSet upgrades.
//
// An exclusive flock on the destination directory serializes overlapping
// daemons during rolling updates, so sweeping orphaned temporaries can never
// delete a file another daemon is still writing. An identical, regular,
// mode-0755 binary is left untouched.
func installSelf(dst string) error {
	if dst == "" {
		return nil
	}
	self, err := os.Open("/proc/self/exe")
	if err != nil {
		exe, exeErr := os.Executable()
		if exeErr != nil {
			return fmt.Errorf("locate executable: %w", exeErr)
		}
		if self, err = os.Open(exe); err != nil {
			return fmt.Errorf("open self: %w", err)
		}
	}
	defer func() { _ = self.Close() }()
	return installFrom(self, dst)
}

func installFrom(src *os.File, dst string) error {
	dirFD, err := openDirNoFollow(filepath.Dir(dst), true)
	if err != nil {
		return fmt.Errorf("open hook dir: %w", err)
	}
	defer func() { _ = unix.Close(dirFD) }()
	if err := flockRetry(dirFD, unix.LOCK_EX); err != nil {
		return fmt.Errorf("lock hook dir: %w", err)
	}
	name := filepath.Base(dst)
	sweepHookTmp(dirFD, name)

	if same, err := sameContentAt(dirFD, name, src); err == nil && same {
		return nil
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("rewind self: %w", err)
	}
	return writeFileAtomicAt(dirFD, name, src, 0o755)
}

// sweepHookTmp removes temporaries left by crashed installers. The caller
// holds the directory flock.
func sweepHookTmp(dirFD int, dstName string) {
	dup, err := unix.Dup(dirFD)
	if err != nil {
		return
	}
	d := os.NewFile(uintptr(dup), "hook-dir")
	defer func() { _ = d.Close() }()
	names, _ := d.Readdirnames(-1)
	for _, n := range names {
		if n != dstName && strings.HasPrefix(n, hookTmpPrefix) && strings.HasSuffix(n, ".tmp") {
			_ = unix.Unlinkat(dirFD, n, 0)
		}
	}
}

// sameContentAt reports whether dirFD/name is a regular 0755 file whose bytes
// equal src.
func sameContentAt(dirFD int, name string, src *os.File) (bool, error) {
	fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return false, err
	}
	dst := os.NewFile(uintptr(fd), name)
	defer func() { _ = dst.Close() }()
	dfi, err := dst.Stat()
	if err != nil || !dfi.Mode().IsRegular() || dfi.Mode().Perm() != 0o755 {
		return false, err
	}
	sfi, err := src.Stat()
	if err != nil || sfi.Size() != dfi.Size() {
		return false, err
	}
	if _, err := src.Seek(0, io.SeekStart); err != nil {
		return false, err
	}
	var a, b [64 << 10]byte
	for {
		n, errA := io.ReadFull(src, a[:])
		m, errB := io.ReadFull(dst, b[:n])
		if m != n || !bytes.Equal(a[:n], b[:m]) {
			return false, nil
		}
		if errors.Is(errA, io.EOF) || errors.Is(errA, io.ErrUnexpectedEOF) {
			return true, nil
		}
		if errA != nil {
			return false, errA
		}
		if errB != nil {
			return false, errB
		}
	}
}

// livenessLock is held (LOCK_EX) by the daemon for its entire lifetime. The
// kernel drops it the instant the process exits for any reason, including
// SIGKILL and OOM, so liveness needs no timers, wakeups, or disk writes and is
// immune to wall-clock jumps.
type livenessLock struct{ f *os.File }

func acquireLivenessLock(path string) (*livenessLock, error) {
	dirFD, err := openDirNoFollow(filepath.Dir(path), true)
	if err != nil {
		return nil, err
	}
	defer func() { _ = unix.Close(dirFD) }()
	fd, err := unix.Openat(dirFD, filepath.Base(path), unix.O_RDWR|unix.O_CREAT|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("live file %s is not a regular file", path)
	}
	if err := flockRetry(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, fmt.Errorf("live file %s is locked by another running daemon", path)
		}
		return nil, err
	}
	_ = f.Truncate(0)
	_, _ = f.WriteAt([]byte(version+"\n"), 0)
	return &livenessLock{f: f}, nil
}

func (l *livenessLock) release(path string) {
	if l == nil {
		return
	}
	removeFileNoFollow(path)
	_ = l.f.Close()
}

// probeLiveness succeeds only while another process holds the liveness lock.
func probeLiveness(path string) error {
	if _, err := lstatRegular(path, "overlay-nri live file"); err != nil {
		return fmt.Errorf("overlay-nri not alive: %w", err)
	}
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return fmt.Errorf("overlay-nri not alive: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	err = flockRetry(fd, unix.LOCK_SH|unix.LOCK_NB)
	switch {
	case errors.Is(err, unix.EWOULDBLOCK):
		return nil
	case err == nil:
		return fmt.Errorf("overlay-nri not alive: no daemon holds the liveness lock on %s", path)
	default:
		return fmt.Errorf("overlay-nri liveness lock probe: %w", err)
	}
}
