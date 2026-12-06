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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const (
	legacyMergedDir         = "merged"
	legacyOpaqueFile        = "opaque-dirs.json"
	legacyGenerationFile    = "generation.json"
	xattrTrustedOpaque      = "trusted.overlay.opaque"
	xattrUserOpaque         = "user.overlay.opaque"
	xattrTrustedWhiteout    = "trusted.overlay.whiteout"
	xattrUserWhiteout       = "user.overlay.whiteout"
	resolveBeneathNoSymlink = unix.RESOLVE_BENEATH | unix.RESOLVE_NO_SYMLINKS
	maxOpenRecursionDepth   = 32
)

var metaTmpSeq atomic.Uint64

// PrepareRootDisk validates or resets the persistent root disk directory layout
// and base image pin strictly via openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)
// so symlinks planted inside upper/ can never escape the root disk mount.
func PrepareRootDisk(rootDisk, imageRef, imageDigest string, reset bool) (BaseImageMeta, error) {
	if err := validateRootDiskHostPath(rootDisk); err != nil {
		return BaseImageMeta{}, fmt.Errorf("invalid rootdisk path %q: %w", rootDisk, err)
	}

	rootFD, err := unix.Open(rootDisk, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return BaseImageMeta{}, fmt.Errorf("open rootdisk %s: %w", rootDisk, err)
	}
	defer func() { _ = unix.Close(rootFD) }()

	return prepareRootDiskAt(rootFD, imageRef, imageDigest, reset)
}

func prepareRootDiskAt(rootFD int, imageRef, imageDigest string, reset bool) (BaseImageMeta, error) {
	metaFD, err := ensureRealDirAt(rootFD, MetaDir, 0o755)
	if err != nil {
		return BaseImageMeta{}, fmt.Errorf("ensure %s: %w", MetaDir, err)
	}
	defer func() { _ = unix.Close(metaFD) }()

	if err := flockEx(metaFD); err != nil {
		return BaseImageMeta{}, fmt.Errorf("lock %s: %w", MetaDir, err)
	}

	existing, readErr := readBaseImageMetaAt(metaFD)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		return BaseImageMeta{}, readErr
	}

	if reset {
		for _, dir := range []string{UpperDir, WorkDir, legacyMergedDir} {
			if err := removeEntryAt(rootFD, dir); err != nil {
				return BaseImageMeta{}, fmt.Errorf("reset %s: %w", dir, err)
			}
		}
		if err := ensureOverlayDirsAt(rootFD); err != nil {
			return BaseImageMeta{}, err
		}
		rebaseCount := 1
		if existing != nil {
			rebaseCount = existing.RebaseCount + 1
		}
		meta := BaseImageMeta{
			ImageRef:       imageRef,
			ImageDigest:    imageDigest,
			CreatedAt:      time.Now().UTC(),
			RebaseCount:    rebaseCount,
			XattrNamespace: XattrNamespaceUser,
		}
		if err := writeBaseImageMetaAt(metaFD, meta); err != nil {
			return BaseImageMeta{}, err
		}
		clearLegacyMetaFilesAt(metaFD)
		return meta, nil
	}

	if err := ensureOverlayDirsAt(rootFD); err != nil {
		return BaseImageMeta{}, err
	}

	empty, err := dirIsEmptyAt(rootFD, UpperDir)
	if err != nil {
		return BaseImageMeta{}, err
	}

	if empty {
		meta := BaseImageMeta{
			ImageRef:       imageRef,
			ImageDigest:    imageDigest,
			CreatedAt:      time.Now().UTC(),
			XattrNamespace: XattrNamespaceUser,
		}
		if existing != nil {
			meta.RebaseCount = existing.RebaseCount
		}
		if err := writeBaseImageMetaAt(metaFD, meta); err != nil {
			return BaseImageMeta{}, err
		}
		clearLegacyMetaFilesAt(metaFD)
		return meta, nil
	}

	// Non-empty upper/: enforce base image digest pin.
	if existing == nil {
		return BaseImageMeta{}, fmt.Errorf(
			"root disk has data in %s/ but no %s/%s; refusing to mount %s",
			UpperDir, MetaDir, BaseImageFile, imageRef)
	}
	if imageDigest != "" && existing.ImageDigest != "" &&
		normalizeDigest(existing.ImageDigest) != normalizeDigest(imageDigest) {
		return BaseImageMeta{}, fmt.Errorf(
			"base image digest mismatch: root disk is pinned to %s (%s) but container uses %s (%s)",
			existing.ImageRef, existing.ImageDigest, imageRef, imageDigest)
	}

	// One-time idempotent migration for pre-userxattr volumes (v0.7.x):
	// promote trusted.overlay.* xattrs on upper/ to user.overlay.* so the
	// userxattr overlay mount and unprivileged commit scanner see them.
	if existing.XattrNamespace != XattrNamespaceUser {
		upperFD, err := openRealDirAt(rootFD, UpperDir)
		if err != nil {
			return BaseImageMeta{}, fmt.Errorf("open %s for xattr migration: %w", UpperDir, err)
		}
		migErr := migrateUpperXattrsAt(upperFD)
		_ = unix.Close(upperFD)
		if migErr != nil {
			return BaseImageMeta{}, fmt.Errorf("migrate overlay xattrs to user namespace: %w", migErr)
		}
		existing.XattrNamespace = XattrNamespaceUser
		if err := writeBaseImageMetaAt(metaFD, *existing); err != nil {
			return BaseImageMeta{}, err
		}
		clearLegacyMetaFilesAt(metaFD)
	}

	return *existing, nil
}

// normalizeDigest extracts the canonical "<algo>:<hex>" digest from either a
// bare digest or a "repo@<algo>:<hex>" reference.
func normalizeDigest(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.LastIndex(s, "@"); idx >= 0 && idx+1 < len(s) {
		return s[idx+1:]
	}
	return s
}

func flockEx(fd int) error {
	for {
		err := unix.Flock(fd, unix.LOCK_EX)
		if err == nil || !errors.Is(err, unix.EINTR) {
			return err
		}
	}
}

func ensureOverlayDirsAt(rootFD int) error {
	for _, dir := range []string{UpperDir, WorkDir} {
		fd, err := ensureRealDirAt(rootFD, dir, 0o755)
		if err != nil {
			return fmt.Errorf("ensure %s: %w", dir, err)
		}
		_ = unix.Close(fd)
	}
	return nil
}

func openRealDirAt(parentFD int, name string) (int, error) {
	return unix.Openat2(parentFD, name, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
}

func ensureRealDirAt(parentFD int, name string, mode uint32) (int, error) {
	fd, err := openRealDirAt(parentFD, name)
	if err == nil {
		return fd, nil
	}
	if !errors.Is(err, unix.ENOENT) {
		return -1, err
	}
	if mkErr := unix.Mkdirat(parentFD, name, mode); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
		return -1, mkErr
	}
	return openRealDirAt(parentFD, name)
}

func readDirNamesAt(dirFD int) ([]string, error) {
	dup, err := unix.Dup(dirFD)
	if err != nil {
		return nil, err
	}
	if _, err := unix.Seek(dup, 0, io.SeekStart); err != nil {
		_ = unix.Close(dup)
		return nil, err
	}
	f := os.NewFile(uintptr(dup), "dir")
	if f == nil {
		_ = unix.Close(dup)
		return nil, errors.New("wrap directory descriptor")
	}
	defer func() { _ = f.Close() }()

	names, err := f.Readdirnames(-1)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return names, nil
}

func dirIsEmptyAt(rootFD int, name string) (bool, error) {
	fd, err := openRealDirAt(rootFD, name)
	if errors.Is(err, unix.ENOENT) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("open %s: %w", name, err)
	}
	f := os.NewFile(uintptr(fd), name)
	if f == nil {
		_ = unix.Close(fd)
		return false, errors.New("wrap directory descriptor")
	}
	defer func() { _ = f.Close() }()

	// Read at most 1 entry for O(1) emptiness check even on huge upper/ trees.
	names, err := f.Readdirnames(1)
	if err != nil && !errors.Is(err, io.EOF) {
		return false, fmt.Errorf("read %s: %w", name, err)
	}
	return len(names) == 0, nil
}

func removeEntryAt(parentFD int, name string) error {
	return removeEntryAtDepth(parentFD, name, 0)
}

func removeEntryAtDepth(parentFD int, name string, depth int) error {
	var st unix.Stat_t
	if err := unix.Fstatat(parentFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return unix.Unlinkat(parentFD, name, 0)
	}
	childFD, err := openRealDirAt(parentFD, name)
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		return err
	}
	if depth >= maxOpenRecursionDepth {
		deepErr := removeSubtreeIterative(childFD)
		_ = unix.Close(childFD)
		if deepErr != nil {
			return deepErr
		}
		return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
	}

	// Ensure 0000/0500 directories (such as kernel work/work or user-chmodded
	// dirs in upper/) can always be traversed and unlinked even under rootless.
	_ = unix.Fchmod(childFD, 0o700)
	names, err := readDirNamesAt(childFD)
	if err != nil {
		_ = unix.Close(childFD)
		return err
	}
	for _, entry := range names {
		if err := removeEntryAtDepth(childFD, entry, depth+1); err != nil {
			_ = unix.Close(childFD)
			return err
		}
	}
	_ = unix.Close(childFD)
	return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
}

// removeSubtreeIterative empties subtreeFD using O(1) open file descriptors so
// deeply nested directories in upper/ cannot exhaust RLIMIT_NOFILE.
func removeSubtreeIterative(subtreeFD int) error {
	type frame struct {
		rel      string
		expanded bool
	}
	stack := []frame{{rel: ".", expanded: false}}
	for len(stack) > 0 {
		top := stack[len(stack)-1]
		stack = stack[:len(stack)-1]

		if top.expanded {
			if top.rel == "." {
				continue
			}
			dir := path.Dir(top.rel)
			base := path.Base(top.rel)
			pFD := subtreeFD
			if dir != "." {
				var err error
				pFD, err = openRealDirAt(subtreeFD, dir)
				if err != nil {
					if errors.Is(err, unix.ENOENT) {
						continue
					}
					return err
				}
			}
			rmErr := unix.Unlinkat(pFD, base, unix.AT_REMOVEDIR)
			if dir != "." {
				_ = unix.Close(pFD)
			}
			if rmErr != nil && !errors.Is(rmErr, unix.ENOENT) {
				return rmErr
			}
			continue
		}

		curFD := subtreeFD
		if top.rel != "." {
			var err error
			curFD, err = openRealDirAt(subtreeFD, top.rel)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return err
			}
		}
		_ = unix.Fchmod(curFD, 0o700)
		names, err := readDirNamesAt(curFD)
		if err != nil {
			if top.rel != "." {
				_ = unix.Close(curFD)
			}
			return err
		}
		stack = append(stack, frame{rel: top.rel, expanded: true})
		for _, entry := range names {
			var st unix.Stat_t
			if statErr := unix.Fstatat(curFD, entry, &st, unix.AT_SYMLINK_NOFOLLOW); statErr != nil {
				if errors.Is(statErr, unix.ENOENT) {
					continue
				}
				if top.rel != "." {
					_ = unix.Close(curFD)
				}
				return statErr
			}
			if st.Mode&unix.S_IFMT != unix.S_IFDIR {
				if rmErr := unix.Unlinkat(curFD, entry, 0); rmErr != nil && !errors.Is(rmErr, unix.ENOENT) {
					if top.rel != "." {
						_ = unix.Close(curFD)
					}
					return rmErr
				}
				continue
			}
			childRel := entry
			if top.rel != "." {
				childRel = top.rel + "/" + entry
			}
			stack = append(stack, frame{rel: childRel, expanded: false})
		}
		if top.rel != "." {
			_ = unix.Close(curFD)
		}
	}
	return nil
}

func readBaseImageMetaAt(metaFD int) (*BaseImageMeta, error) {
	fd, err := unix.Openat2(metaFD, BaseImageFile, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		if errors.Is(err, unix.ENOENT) {
			return nil, os.ErrNotExist
		}
		return nil, fmt.Errorf("open %s: %w", BaseImageFile, err)
	}
	f := os.NewFile(uintptr(fd), BaseImageFile)
	defer func() { _ = f.Close() }()

	data, err := io.ReadAll(io.LimitReader(f, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", BaseImageFile, err)
	}
	var meta BaseImageMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("parse %s: %w", BaseImageFile, err)
	}
	return &meta, nil
}

func writeBaseImageMetaAt(metaFD int, meta BaseImageMeta) error {
	if meta.CreatedAt.IsZero() {
		meta.CreatedAt = time.Now().UTC()
	}
	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return fmt.Errorf("encode %s: %w", BaseImageFile, err)
	}
	data = append(data, '\n')

	tmpName := fmt.Sprintf(".%s.%d.%d.tmp", BaseImageFile, os.Getpid(), metaTmpSeq.Add(1))
	fd, err := unix.Openat2(metaFD, tmpName, &unix.OpenHow{
		Flags:   unix.O_WRONLY | unix.O_CREAT | unix.O_EXCL | unix.O_CLOEXEC,
		Mode:    0o600,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return fmt.Errorf("create %s: %w", tmpName, err)
	}
	cleanup := func() { _ = unix.Unlinkat(metaFD, tmpName, 0) }
	if err := writeAllFD(fd, data); err != nil {
		_ = unix.Close(fd)
		cleanup()
		return fmt.Errorf("write %s: %w", tmpName, err)
	}
	if err := unix.Fsync(fd); err != nil {
		_ = unix.Close(fd)
		cleanup()
		return fmt.Errorf("fsync %s: %w", tmpName, err)
	}
	if err := unix.Close(fd); err != nil {
		cleanup()
		return fmt.Errorf("close %s: %w", tmpName, err)
	}
	if err := unix.Renameat(metaFD, tmpName, metaFD, BaseImageFile); err != nil {
		cleanup()
		return fmt.Errorf("rename %s: %w", tmpName, err)
	}
	if err := unix.Fsync(metaFD); err != nil && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("fsync %s: %w", MetaDir, err)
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

// migrateUpperXattrsAt walks upper/ without following symlinks and converts
// trusted.overlay.opaque / trusted.overlay.whiteout to user.overlay.* using O(1) FDs.
func migrateUpperXattrsAt(upperFD int) error {
	queue := []string{""}
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]

		dirFD := upperFD
		if rel != "" {
			var err error
			dirFD, err = openRealDirAt(upperFD, rel)
			if err != nil {
				if errors.Is(err, unix.ENOENT) {
					continue
				}
				return err
			}
		}

		names, err := readDirNamesAt(dirFD)
		if err != nil {
			if rel != "" {
				_ = unix.Close(dirFD)
			}
			return err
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
				return err
			}
			switch st.Mode & unix.S_IFMT {
			case unix.S_IFDIR:
				childFD, err := openRealDirAt(dirFD, name)
				if err != nil {
					if errors.Is(err, unix.ENOENT) {
						continue
					}
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return err
				}
				err = promoteXattrFD(childFD, xattrTrustedOpaque, xattrUserOpaque)
				_ = unix.Close(childFD)
				if err != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return err
				}
				childRel := name
				if rel != "" {
					childRel = rel + "/" + name
				}
				queue = append(queue, childRel)
			case unix.S_IFREG:
				if st.Size != 0 {
					continue
				}
				fileFD, err := unix.Openat2(dirFD, name, &unix.OpenHow{
					Flags:   unix.O_RDONLY | unix.O_NONBLOCK | unix.O_CLOEXEC,
					Resolve: resolveBeneathNoSymlink,
				})
				if err != nil {
					continue
				}
				err = promoteXattrFD(fileFD, xattrTrustedWhiteout, xattrUserWhiteout)
				_ = unix.Close(fileFD)
				if err != nil {
					if rel != "" {
						_ = unix.Close(dirFD)
					}
					return err
				}
			}
		}

		if rel != "" {
			_ = unix.Close(dirFD)
		}
	}
	return nil
}

func promoteXattrFD(fd int, fromAttr, toAttr string) error {
	buf := make([]byte, 32)
	n, err := unix.Fgetxattr(fd, fromAttr, buf)
	if err != nil {
		if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.EOPNOTSUPP) {
			return nil
		}
		return err
	}
	val := []byte(strings.TrimSpace(string(buf[:n])))
	if err := unix.Fsetxattr(fd, toAttr, val, 0); err != nil {
		return fmt.Errorf("set %s: %w", toAttr, err)
	}
	if err := unix.Fremovexattr(fd, fromAttr); err != nil && !errors.Is(err, unix.ENODATA) {
		return fmt.Errorf("remove %s: %w", fromAttr, err)
	}
	return nil
}

func clearLegacyMetaFilesAt(metaFD int) {
	for _, f := range []string{legacyOpaqueFile, legacyGenerationFile} {
		_ = unix.Unlinkat(metaFD, f, 0)
	}
}
