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
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

var (
	userOverlayXattrPrefix = []byte("user.overlay.")
	userOverlayWhiteout    = []byte("user.overlay.whiteout")
)

// InspectRootDisk inspects a persistent rootdisk (or subdir beneath it)
// strictly read-only. It streams upper/ with getdents64 using O(1) memory and
// a bounded number of descriptors, stats only what it reports, and reads
// xattrs only where OverlayFS can store them under the fixed mount options
// (metacopy=off, index=off, redirect_dir=nofollow, userxattr): directories
// (opaque/redirect) and zero-byte regular files (xattr whiteouts).
func InspectRootDisk(rootDisk, subDir string) (InspectReport, error) {
	if err := validateRootDiskHostPath(rootDisk); err != nil {
		return InspectReport{}, fmt.Errorf("invalid rootdisk path %q: %w", rootDisk, err)
	}
	if subDir != "" {
		if err := ValidateSubDir(subDir); err != nil {
			return InspectReport{}, fmt.Errorf("invalid subdir %q: %w", subDir, err)
		}
	}
	report := InspectReport{RootDisk: cleanAbsPath(rootDisk), SubDir: subDir}

	targetFD, err := openTargetDir(rootDisk, subDir, false)
	if err != nil {
		return InspectReport{}, err
	}
	defer func() { _ = unix.Close(targetFD) }()

	if metaFD, err := openRealDirAt(targetFD, MetaDir); err == nil {
		meta, readErr := readBaseImageMetaAt(metaFD)
		_ = unix.Close(metaFD)
		switch {
		case readErr == nil:
			report.MetaPresent, report.Meta = true, meta
		case !errors.Is(readErr, os.ErrNotExist):
			return InspectReport{}, readErr
		}
	} else if !errors.Is(err, unix.ENOENT) {
		return InspectReport{}, fmt.Errorf("open %s: %w", MetaDir, err)
	}

	if workFD, err := openRealDirAt(targetFD, WorkDir); err == nil {
		report.WorkExists = true
		_ = unix.Close(workFD)
	} else if !errors.Is(err, unix.ENOENT) {
		return InspectReport{}, fmt.Errorf("open %s: %w", WorkDir, err)
	}

	var buf [4096]byte
	if err := forEachDirent(targetFD, buf[:], 0, func(name string, _ uint8, _ int64) (bool, error) {
		if strings.HasPrefix(name, resetTrashPrefix) {
			report.ResetTrash++
		}
		return false, nil
	}); err != nil {
		return InspectReport{}, fmt.Errorf("list rootdisk: %w", err)
	}

	upperFD, err := openRealDirAt(targetFD, UpperDir)
	if errors.Is(err, unix.ENOENT) {
		return report, nil
	}
	if err != nil {
		return InspectReport{}, fmt.Errorf("open %s: %w", UpperDir, err)
	}
	defer func() { _ = unix.Close(upperFD) }()
	report.UpperExists = true

	xbuf := make([]byte, 1024)
	visit := func(dirFD int, name string, typ uint8) error {
		switch typ {
		case unix.DT_DIR:
			report.UpperDirs++
		case unix.DT_REG:
			var st unix.Stat_t
			if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return ignoreENOENT(err)
			}
			report.UpperFiles++
			report.UpperBytes += st.Size
			if st.Size != 0 {
				return nil
			}
			n, whiteout, err := zeroSizeFileXattrs(dirFD, name, &xbuf)
			if err != nil {
				return fmt.Errorf("listxattr %s: %w", name, err)
			}
			report.UserOverlayXattrs += n
			if whiteout {
				report.UpperWhiteouts++
			}
		case unix.DT_CHR:
			var st unix.Stat_t
			if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				return ignoreENOENT(err)
			}
			if st.Rdev == 0 {
				report.UpperWhiteouts++
			}
		}
		return nil
	}
	enter := func(fd int) error {
		n, _, err := countOverlayXattrs(&xbuf, func(dest []byte) (int, error) { return unix.Flistxattr(fd, dest) })
		report.UserOverlayXattrs += n
		return err
	}
	if err := walkTreeAt(upperFD, visit, enter); err != nil {
		return InspectReport{}, fmt.Errorf("walk %s: %w", UpperDir, err)
	}
	return report, nil
}

// zeroSizeFileXattrs counts user.overlay.* xattrs on an empty regular file.
func zeroSizeFileXattrs(dirFD int, name string, buf *[]byte) (int64, bool, error) {
	fd, err := unix.Openat2(dirFD, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_NOCTTY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		if errors.Is(err, unix.ENOENT) || errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			return 0, false, nil
		}
		return 0, false, err
	}
	defer func() { _ = unix.Close(fd) }()
	return countOverlayXattrs(buf, func(dest []byte) (int, error) { return unix.Flistxattr(fd, dest) })
}

func countOverlayXattrs(buf *[]byte, listFn func([]byte) (int, error)) (count int64, whiteout bool, err error) {
	n, err := listFn(*buf)
	if errors.Is(err, unix.ERANGE) {
		var sz int
		if sz, err = listFn(nil); err == nil && sz > 0 {
			*buf = make([]byte, sz)
			n, err = listFn(*buf)
		}
	}
	if err != nil {
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOENT) {
			return 0, false, nil
		}
		return 0, false, err
	}
	for entry := range bytes.SplitSeq((*buf)[:n], []byte{0}) {
		if bytes.HasPrefix(entry, userOverlayXattrPrefix) {
			count++
			whiteout = whiteout || bytes.Equal(entry, userOverlayWhiteout)
		}
	}
	return count, whiteout, nil
}
