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
	userOverlayXattrPrefix    = []byte("user.overlay.")
	trustedOverlayXattrPrefix = []byte("trusted.overlay.")
)

// InspectRootDisk inspects a persistent rootdisk (or subdir beneath it) strictly
// read-only using openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS) and an O(1) FD
// iterative BFS traversal of upper/.
func InspectRootDisk(rootDisk, subDir string) (InspectReport, error) {
	if err := validateRootDiskHostPath(rootDisk); err != nil {
		return InspectReport{}, fmt.Errorf("invalid rootdisk path %q: %w", rootDisk, err)
	}
	if subDir != "" {
		if err := validateSubDirPath(subDir); err != nil {
			return InspectReport{}, fmt.Errorf("invalid subdir %q: %w", subDir, err)
		}
	}

	cleanRoot := cleanAbsPath(rootDisk)
	report := InspectReport{
		RootDisk: cleanRoot,
		SubDir:   subDir,
	}

	rootFD, err := unix.Open(cleanRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return InspectReport{}, fmt.Errorf("open rootdisk %s: %w", cleanRoot, err)
	}
	defer func() { _ = unix.Close(rootFD) }()

	targetFD, closeTarget, err := openTargetDirReadOnlyAt(rootFD, subDir)
	if err != nil {
		return InspectReport{}, err
	}
	defer closeTarget()

	metaFD, err := openRealDirAt(targetFD, MetaDir)
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			return InspectReport{}, fmt.Errorf("open %s: %w", MetaDir, err)
		}
	} else {
		meta, readErr := readBaseImageMetaAt(metaFD)
		_ = unix.Close(metaFD)
		if readErr != nil {
			if !errors.Is(readErr, os.ErrNotExist) {
				return InspectReport{}, readErr
			}
		} else {
			report.MetaPresent = true
			report.Meta = meta
		}
	}

	workFD, err := openRealDirAt(targetFD, WorkDir)
	if err != nil {
		if !errors.Is(err, unix.ENOENT) {
			return InspectReport{}, fmt.Errorf("open %s: %w", WorkDir, err)
		}
	} else {
		report.WorkExists = true
		_ = unix.Close(workFD)
	}

	upperFD, err := openRealDirAt(targetFD, UpperDir)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return report, nil
		}
		return InspectReport{}, fmt.Errorf("open %s: %w", UpperDir, err)
	}
	defer func() { _ = unix.Close(upperFD) }()
	report.UpperExists = true

	if err := walkUpperInspectAt(upperFD, &report); err != nil {
		return InspectReport{}, err
	}
	return report, nil
}

func openTargetDirReadOnlyAt(rootFD int, subDir string) (int, func(), error) {
	if subDir == "" {
		return rootFD, func() {}, nil
	}
	curFD := rootFD
	for seg := range strings.SplitSeq(subDir, "/") {
		nextFD, err := openRealDirAt(curFD, seg)
		if curFD != rootFD {
			_ = unix.Close(curFD)
		}
		if err != nil {
			return -1, func() {}, fmt.Errorf("open subdir %q segment %q: %w", subDir, seg, err)
		}
		curFD = nextFD
	}
	return curFD, func() { _ = unix.Close(curFD) }, nil
}

func walkUpperInspectAt(upperFD int, report *InspectReport) error {
	xattrBuf := make([]byte, 1024)
	queue := []string{""}

	for i := 0; i < len(queue); i++ {
		rel := queue[i]
		dirFD := upperFD
		if rel != "" {
			var err error
			dirFD, err = openRealDirAt(upperFD, rel)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return fmt.Errorf("open %s/%s: %w", UpperDir, rel, err)
			}
		}

		names, err := readDirNamesAt(dirFD)
		if err != nil {
			if rel != "" {
				_ = unix.Close(dirFD)
			}
			return fmt.Errorf("read %s/%s: %w", UpperDir, rel, err)
		}

		for _, name := range names {
			var st unix.Stat_t
			if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				if rel != "" {
					_ = unix.Close(dirFD)
				}
				return fmt.Errorf("stat %s/%s: %w", UpperDir, joinRel(rel, name), err)
			}

			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				report.UpperDirs++
				childFD, err := openRealDirAt(dirFD, name)
				if err != nil {
					if errors.Is(err, unix.ENOENT) {
						continue
					}
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("open dir %s/%s: %w", UpperDir, joinRel(rel, name), err)
				}
				u, tr, xErr := countOverlayXattrsFD(childFD, &xattrBuf)
				_ = unix.Close(childFD)
				if xErr != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("listxattr %s/%s: %w", UpperDir, joinRel(rel, name), xErr)
				}
				report.UserOverlayXattrs += u
				report.TrustedOverlayXattrs += tr
				queue = append(queue, joinRel(rel, name))

			case unix.S_IFREG:
				report.UpperFiles++
				report.UpperBytes += st.Size
				fileFD, err := unix.Openat2(dirFD, name, &unix.OpenHow{
					Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
					Resolve: resolveBeneathNoSymlink,
				})
				var u, tr int64
				var xErr error
				switch {
				case err == nil:
					u, tr, xErr = countOverlayXattrsFD(fileFD, &xattrBuf)
					_ = unix.Close(fileFD)
				case errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM):
					u, tr, xErr = countOverlayXattrsPath(fmt.Sprintf("/proc/self/fd/%d/%s", dirFD, name), &xattrBuf)
				case errors.Is(err, unix.ENOENT):
					continue
				default:
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("open file %s/%s: %w", UpperDir, joinRel(rel, name), err)
				}
				if xErr != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("listxattr %s/%s: %w", UpperDir, joinRel(rel, name), xErr)
				}
				report.UserOverlayXattrs += u
				report.TrustedOverlayXattrs += tr

			case unix.S_IFCHR:
				if st.Rdev == 0 {
					report.UpperWhiteouts++
				}
				u, tr, xErr := countOverlayXattrsPath(fmt.Sprintf("/proc/self/fd/%d/%s", dirFD, name), &xattrBuf)
				if xErr != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("listxattr %s/%s: %w", UpperDir, joinRel(rel, name), xErr)
				}
				report.UserOverlayXattrs += u
				report.TrustedOverlayXattrs += tr

			default:
				u, tr, xErr := countOverlayXattrsPath(fmt.Sprintf("/proc/self/fd/%d/%s", dirFD, name), &xattrBuf)
				if xErr != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return fmt.Errorf("listxattr %s/%s: %w", UpperDir, joinRel(rel, name), xErr)
				}
				report.UserOverlayXattrs += u
				report.TrustedOverlayXattrs += tr
			}
		}

		if rel != "" {
			_ = unix.Close(dirFD)
		}
	}
	return nil
}

func joinRel(rel, name string) string {
	if rel == "" {
		return name
	}
	return rel + "/" + name
}

func countOverlayXattrsFD(fd int, buf *[]byte) (int64, int64, error) {
	return countOverlayXattrs(buf, func(dest []byte) (int, error) {
		return unix.Flistxattr(fd, dest)
	})
}

func countOverlayXattrsPath(p string, buf *[]byte) (int64, int64, error) {
	return countOverlayXattrs(buf, func(dest []byte) (int, error) {
		return unix.Llistxattr(p, dest)
	})
}

func countOverlayXattrs(buf *[]byte, listFn func([]byte) (int, error)) (userCount, trustedCount int64, err error) {
	n, err := listFn(*buf)
	if errors.Is(err, unix.ERANGE) {
		sz, szErr := listFn(nil)
		if szErr != nil {
			if isIgnorableXattrErr(szErr) {
				return 0, 0, nil
			}
			return 0, 0, szErr
		}
		if sz <= 0 {
			return 0, 0, nil
		}
		*buf = make([]byte, sz)
		n, err = listFn(*buf)
	}
	if err != nil {
		if isIgnorableXattrErr(err) {
			return 0, 0, nil
		}
		return 0, 0, err
	}
	userCount, trustedCount = countOverlayXattrBytes((*buf)[:n])
	return userCount, trustedCount, nil
}

func isIgnorableXattrErr(err error) bool {
	return errors.Is(err, unix.ENODATA) ||
		errors.Is(err, unix.EOPNOTSUPP) ||
		errors.Is(err, unix.ENOENT)
}

func countOverlayXattrBytes(data []byte) (userCount, trustedCount int64) {
	for len(data) > 0 {
		idx := bytes.IndexByte(data, 0)
		var entry []byte
		if idx < 0 {
			entry = data
			data = nil
		} else {
			entry = data[:idx]
			data = data[idx+1:]
		}
		if bytes.HasPrefix(entry, userOverlayXattrPrefix) {
			userCount++
		} else if bytes.HasPrefix(entry, trustedOverlayXattrPrefix) {
			trustedCount++
		}
	}
	return userCount, trustedCount
}
