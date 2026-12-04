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
	"strings"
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
)

// PrepareRootDisk validates or resets the persistent root disk directory layout
// and base image pin strictly via openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)
// so symlinks planted inside upper/ can never escape the root disk mount.
func PrepareRootDisk(rootDisk, imageRef, imageDigest string, reset bool) (BaseImageMeta, error) {
	if err := validateContainerPath(rootDisk); err != nil {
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
	defer func() { _ = unix.Close(fd) }()

	names, err := readDirNamesAt(fd)
	if err != nil {
		return false, fmt.Errorf("read %s: %w", name, err)
	}
	return len(names) == 0, nil
}

func removeEntryAt(parentFD int, name string) error {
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
	// Ensure 0000/0500 directories (such as kernel work/work or user-chmodded
	// dirs in upper/) can always be traversed and unlinked even under rootless.
	_ = unix.Fchmod(childFD, 0o700)
	names, err := readDirNamesAt(childFD)
	if err != nil {
		_ = unix.Close(childFD)
		return err
	}
	for _, entry := range names {
		if err := removeEntryAt(childFD, entry); err != nil {
			_ = unix.Close(childFD)
			return err
		}
	}
	_ = unix.Close(childFD)
	return unix.Unlinkat(parentFD, name, unix.AT_REMOVEDIR)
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

	tmpName := fmt.Sprintf(".%s.%d.tmp", BaseImageFile, os.Getpid())
	fd, err := unix.Openat2(metaFD, tmpName, &unix.OpenHow{
		Flags:   unix.O_WRONLY | unix.O_CREAT | unix.O_TRUNC | unix.O_CLOEXEC,
		Mode:    0o600,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return fmt.Errorf("create %s: %w", tmpName, err)
	}
	cleanup := func() { _ = unix.Unlinkat(metaFD, tmpName, 0) }
	if _, err := unix.Write(fd, data); err != nil {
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

// migrateUpperXattrsAt walks upper/ without following symlinks and converts
// trusted.overlay.opaque / trusted.overlay.whiteout to user.overlay.*.
func migrateUpperXattrsAt(dirFD int) error {
	names, err := readDirNamesAt(dirFD)
	if err != nil {
		return err
	}
	for _, name := range names {
		var st unix.Stat_t
		if err := unix.Fstatat(dirFD, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			if errors.Is(err, unix.ENOENT) {
				continue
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
				return err
			}
			err = promoteXattrFD(childFD, xattrTrustedOpaque, xattrUserOpaque)
			if err == nil {
				err = migrateUpperXattrsAt(childFD)
			}
			_ = unix.Close(childFD)
			if err != nil {
				return err
			}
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
				return err
			}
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
