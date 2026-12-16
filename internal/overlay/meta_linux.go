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
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var errMetaCorrupt = errors.New("corrupt base-image metadata")

const (
	resetTrashPrefix = ".reset-trash-"
	maxMetaFileSize  = 1 << 20
	// upper/ becomes the container's "/" and must stay traversable by
	// non-root container users; .meta/ and work/ are private to the host.
	upperDirMode   = 0o755
	privateDirMode = 0o700
)

// PrepareRootDisk validates, optionally resets, and pins the base image of the
// persistent rootdisk (or an isolated subdirectory beneath it). Every path is
// resolved with openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS) under an
// exclusive flock on .meta/, so symlinks planted in the volume can never
// escape it and concurrent hooks on the same volume serialize.
func PrepareRootDisk(rootDisk string, opts PrepareOptions) (BaseImageMeta, error) {
	meta, targetFD, metaFD, err := prepareRootDiskLocked(rootDisk, opts)
	if metaFD >= 0 {
		_ = unix.Close(metaFD)
	}
	if targetFD >= 0 {
		_ = unix.Close(targetFD)
	}
	return meta, err
}

// prepareRootDiskLocked performs PrepareRootDisk and returns open targetFD and
// metaFD with the exclusive flock still held on metaFD. The caller must close
// both descriptors (releasing the flock after mounting overlayfs).
func prepareRootDiskLocked(rootDisk string, opts PrepareOptions) (BaseImageMeta, int, int, error) {
	if err := validateRootDiskHostPath(rootDisk); err != nil {
		return BaseImageMeta{}, -1, -1, fmt.Errorf("invalid rootdisk path %q: %w", rootDisk, err)
	}
	if err := ValidateDigestMismatchPolicy(opts.OnDigestMismatch); err != nil {
		return BaseImageMeta{}, -1, -1, err
	}
	if err := validateResetGeneration(opts.ResetGeneration); err != nil {
		return BaseImageMeta{}, -1, -1, fmt.Errorf("invalid reset-generation: %w", err)
	}
	if opts.SubDir != "" {
		if err := ValidateSubDir(opts.SubDir); err != nil {
			return BaseImageMeta{}, -1, -1, fmt.Errorf("invalid subdir %q: %w", opts.SubDir, err)
		}
	}
	var deadline time.Time
	if opts.CleanupBudget > 0 {
		deadline = time.Now().Add(opts.CleanupBudget)
	}

	targetFD, err := openTargetDir(rootDisk, opts.SubDir, true)
	if err != nil {
		return BaseImageMeta{}, -1, -1, err
	}

	metaFD, err := ensureRealDirAt(targetFD, MetaDir, privateDirMode, true)
	if err != nil {
		_ = unix.Close(targetFD)
		return BaseImageMeta{}, -1, -1, fmt.Errorf("ensure %s: %w", MetaDir, err)
	}
	if err := flockEx(metaFD); err != nil {
		_ = unix.Close(metaFD)
		_ = unix.Close(targetFD)
		return BaseImageMeta{}, -1, -1, fmt.Errorf("lock %s: %w", MetaDir, err)
	}

	sweepMetaTmpAt(metaFD)
	existing, err := readBaseImageMetaAt(metaFD)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		if opts.Reset && errors.Is(err, errMetaCorrupt) {
			existing = nil
		} else {
			_ = unix.Close(metaFD)
			_ = unix.Close(targetFD)
			return BaseImageMeta{}, -1, -1, err
		}
	}

	meta, err := prepareLocked(targetFD, metaFD, existing, opts)
	if err != nil {
		_ = unix.Close(metaFD)
		_ = unix.Close(targetFD)
		return BaseImageMeta{}, -1, -1, err
	}
	// Reclaim reset trash (including leftovers of earlier budget-limited
	// cleanups) within the remaining budget; trash is outside upper/ and is
	// never visible to the container, so leftovers are harmless.
	if err := sweepResetTrashAt(targetFD, deadline); err != nil && !errors.Is(err, errCleanupBudget) {
		_ = unix.Close(metaFD)
		_ = unix.Close(targetFD)
		return BaseImageMeta{}, -1, -1, fmt.Errorf("remove reset trash: %w", err)
	}
	return meta, targetFD, metaFD, nil
}

// openTargetDir opens rootDisk/subDir as a real directory, optionally creating
// missing subdir segments.
func openTargetDir(rootDisk, subDir string, create bool) (int, error) {
	cleanRoot := cleanAbsPath(rootDisk)
	fd, err := unix.Open(cleanRoot, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open rootdisk %s: %w", cleanRoot, err)
	}
	if subDir == "" {
		return fd, nil
	}
	for seg := range strings.SplitSeq(subDir, "/") {
		var next int
		if create {
			next, err = ensureRealDirAt(fd, seg, upperDirMode, false)
		} else {
			next, err = openRealDirAt(fd, seg)
		}
		_ = unix.Close(fd)
		if err != nil {
			return -1, fmt.Errorf("open subdir %q segment %q: %w", subDir, seg, err)
		}
		fd = next
	}
	return fd, nil
}

func prepareLocked(targetFD, metaFD int, existing *BaseImageMeta, opts PrepareOptions) (BaseImageMeta, error) {
	upperEmpty, workEmpty := true, true
	if !opts.Reset {
		var err error
		if upperEmpty, err = dirIsEmptyAt(targetFD, UpperDir); err != nil {
			return BaseImageMeta{}, err
		}
		if workEmpty, err = dirIsEmptyAt(targetFD, WorkDir); err != nil {
			return BaseImageMeta{}, err
		}
	}
	generationChanged := opts.ResetGeneration != "" && (existing == nil || existing.ResetGeneration != opts.ResetGeneration)
	if opts.Reset || (generationChanged && (!upperEmpty || !workEmpty || existing != nil)) {
		return resetAt(targetFD, metaFD, existing, opts)
	}
	if existing != nil && existing.XattrNamespace != "" && existing.XattrNamespace != XattrNamespaceUser {
		return BaseImageMeta{}, fmt.Errorf(
			"%s/%s records unsupported xattrNamespace %q (only %q is supported); reset the volume",
			MetaDir, BaseImageFile, existing.XattrNamespace, XattrNamespaceUser)
	}
	if err := ensureOverlayDirsAt(targetFD); err != nil {
		return BaseImageMeta{}, err
	}

	if upperEmpty {
		if err := chownUpperAt(targetFD, opts.OwnerUID, opts.OwnerGID); err != nil {
			return BaseImageMeta{}, err
		}
		meta := newMeta(opts, 0)
		if existing != nil {
			meta.RebaseCount = existing.RebaseCount
		}
		return meta, writeBaseImageMetaAt(metaFD, meta)
	}

	// Non-empty upper/: enforce the base image digest pin (fail closed when
	// pinned to a non-empty digest and the incoming container digest is empty).
	if existing == nil {
		return BaseImageMeta{}, fmt.Errorf(
			"root disk has data in %s/ but no %s/%s; refusing to mount %s",
			UpperDir, MetaDir, BaseImageFile, opts.ImageRef)
	}
	if existing.ImageDigest != "" && opts.ImageDigest == "" {
		return BaseImageMeta{}, fmt.Errorf(
			"base image digest missing: root disk is pinned to %s (%s) but container image %s has no digest",
			existing.ImageRef, existing.ImageDigest, opts.ImageRef)
	}
	if existing.ImageDigest == "" ||
		normalizeDigest(existing.ImageDigest) == normalizeDigest(opts.ImageDigest) {
		return *existing, nil
	}
	switch opts.OnDigestMismatch {
	case DigestMismatchReset:
		return resetAt(targetFD, metaFD, existing, opts)
	case DigestMismatchAllow:
		_, _ = fmt.Fprintf(os.Stderr,
			"overlay-nri: warning: base image digest mismatch allowed (pinned %s (%s), incoming %s (%s)); keeping existing %s/\n",
			existing.ImageRef, existing.ImageDigest, opts.ImageRef, opts.ImageDigest, UpperDir)
		meta := *existing
		if opts.ImageRef != "" {
			meta.ImageRef = opts.ImageRef
		}
		meta.ImageDigest = opts.ImageDigest
		meta.RebaseCount++
		if opts.ResetGeneration != "" {
			meta.ResetGeneration = opts.ResetGeneration
		}
		meta.XattrNamespace = XattrNamespaceUser
		return meta, writeBaseImageMetaAt(metaFD, meta)
	default:
		return BaseImageMeta{}, fmt.Errorf(
			"base image digest mismatch: root disk is pinned to %s (%s) but container uses %s (%s)",
			existing.ImageRef, existing.ImageDigest, opts.ImageRef, opts.ImageDigest)
	}
}

func newMeta(opts PrepareOptions, rebaseCount int) BaseImageMeta {
	return BaseImageMeta{
		ImageRef:        opts.ImageRef,
		ImageDigest:     opts.ImageDigest,
		CreatedAt:       time.Now().UTC(),
		RebaseCount:     rebaseCount,
		ResetGeneration: opts.ResetGeneration,
		XattrNamespace:  XattrNamespaceUser,
	}
}

// resetAt switches to a fresh upper/ and work/ in O(1): the old directories
// are renamed into .reset-trash-* siblings (outside the overlay), new ones are
// created, and metadata is durably rewritten. Trash is deleted afterwards by
// sweepResetTrashAt within the cleanup budget.
func resetAt(targetFD, metaFD int, existing *BaseImageMeta, opts PrepareOptions) (BaseImageMeta, error) {
	prefix := resetTrashPrefix + strconv.Itoa(os.Getpid()) + "."
	for _, dir := range []string{UpperDir, WorkDir} {
		trashName := prefix + strconv.FormatUint(tmpSeq.Add(1), 10) + "." + dir
		if err := unix.Renameat(targetFD, dir, targetFD, trashName); err != nil && !errors.Is(err, unix.ENOENT) {
			return BaseImageMeta{}, fmt.Errorf("rename %s to %s: %w", dir, trashName, err)
		}
	}
	if err := ensureOverlayDirsAt(targetFD); err != nil {
		return BaseImageMeta{}, err
	}
	if err := chownUpperAt(targetFD, opts.OwnerUID, opts.OwnerGID); err != nil {
		return BaseImageMeta{}, err
	}
	if err := unix.Fsync(targetFD); err != nil && !errors.Is(err, unix.EINVAL) {
		return BaseImageMeta{}, fmt.Errorf("fsync target dir: %w", err)
	}
	rebaseCount := 1
	if existing != nil {
		rebaseCount = existing.RebaseCount + 1
	}
	meta := newMeta(opts, rebaseCount)
	return meta, writeBaseImageMetaAt(metaFD, meta)
}

// sweepResetTrashAt removes every .reset-trash-* entry under targetFD. The
// caller holds the .meta flock, so no other hook is renaming into trash.
func sweepResetTrashAt(targetFD int, deadline time.Time) error {
	var buf [4096]byte
	var names []string
	err := forEachDirent(targetFD, buf[:], 0, func(name string, _ uint8, _ int64) (bool, error) {
		if strings.HasPrefix(name, resetTrashPrefix) {
			names = append(names, name)
		}
		return false, nil
	})
	if err != nil {
		return err
	}
	for _, name := range names {
		if err := removeTreeAt(targetFD, name, deadline); err != nil {
			return err
		}
	}
	return nil
}

// sweepMetaTmpAt removes base-image.json temporaries left by crashed writers.
func sweepMetaTmpAt(metaFD int) {
	var buf [4096]byte
	tmpPrefix := "." + BaseImageFile + "."
	_ = forEachDirent(metaFD, buf[:], 0, func(name string, _ uint8, _ int64) (bool, error) {
		if strings.HasPrefix(name, tmpPrefix) && strings.HasSuffix(name, ".tmp") {
			_ = unix.Unlinkat(metaFD, name, 0)
		}
		return false, nil
	})
}

// chownUpperAt assigns upper/ to the host IDs container root maps to. Each
// side is changed independently; a value <= 0 leaves that side unchanged.
func chownUpperAt(targetFD, uid, gid int) error {
	if uid <= 0 {
		uid = -1
	}
	if gid <= 0 {
		gid = -1
	}
	if uid < 0 && gid < 0 {
		return nil
	}
	fd, err := openRealDirAt(targetFD, UpperDir)
	if err != nil {
		return fmt.Errorf("open %s for chown: %w", UpperDir, err)
	}
	defer func() { _ = unix.Close(fd) }()
	if err := unix.Fchown(fd, uid, gid); err != nil {
		return fmt.Errorf("fchown %s (%d:%d): %w", UpperDir, uid, gid, err)
	}
	return nil
}

func ensureOverlayDirsAt(targetFD int) error {
	fd, err := ensureRealDirAt(targetFD, UpperDir, upperDirMode, false)
	if err != nil {
		return fmt.Errorf("ensure %s: %w", UpperDir, err)
	}
	_ = unix.Close(fd)
	if fd, err = ensureRealDirAt(targetFD, WorkDir, privateDirMode, true); err != nil {
		return fmt.Errorf("ensure %s: %w", WorkDir, err)
	}
	_ = unix.Close(fd)
	return nil
}

// normalizeDigest extracts the canonical "<algo>:<hex>" digest from either a
// bare digest or a "repo@<algo>:<hex>" reference.
func normalizeDigest(s string) string {
	return canonicalDigest(s)
}

func readBaseImageMetaAt(metaFD int) (*BaseImageMeta, error) {
	data, err := readFileAt(metaFD, BaseImageFile, maxMetaFileSize)
	if errors.Is(err, unix.ENOENT) {
		return nil, os.ErrNotExist
	}
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", BaseImageFile, err)
	}
	var meta BaseImageMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, fmt.Errorf("parse %s: %w: %w", BaseImageFile, errMetaCorrupt, err)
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
	return writeAtomicFileAt(metaFD, BaseImageFile, append(data, '\n'), 0o600)
}
