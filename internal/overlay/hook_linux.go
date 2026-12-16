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
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	shmKeptFlags = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC |
		unix.MS_SYNCHRONOUS | unix.MS_MANDLOCK | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME
	resolveInRootSafe = unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS | unix.RESOLVE_NO_XDEV
	maxBundleConfig   = 16 << 20
	// The stage tmpfs only holds empty mountpoint directories.
	stageTmpfsOpts = "size=64k,nr_inodes=64,mode=0700"
)

type devIno struct{ dev, ino uint64 }

func fdDevIno(fd int) devIno {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return devIno{}
	}
	return devIno{uint64(st.Dev), st.Ino} //nolint:unconvert
}

func procFDPath(fd int) string {
	return "/proc/self/fd/" + strconv.Itoa(fd)
}

// ociHookState is the subset of OCI Runtime Spec State JSON sent on stdin.
type ociHookState struct {
	Bundle string `json:"bundle"`
}

// ociIDMapping mirrors one entry in OCI Linux IDMappings.
type ociIDMapping struct {
	ContainerID uint32 `json:"containerID"`
	HostID      uint32 `json:"hostID"`
	Size        uint32 `json:"size"`
}

// ociConfig is the subset of <bundle>/config.json needed to locate rootfs and
// optional user namespace UID/GID mappings.
type ociConfig struct {
	Root struct {
		Path string `json:"path"`
	} `json:"root"`
	Linux struct {
		UIDMappings []ociIDMapping `json:"uidMappings"`
		GIDMappings []ociIDMapping `json:"gidMappings"`
	} `json:"linux"`
}

// RunOCIHook executes the OCI CreateContainer hook inside the container's mount
// namespace right before runc runs pivot_root, finalizeRootfs and Seccomp setup.
func RunOCIHook(stdin io.Reader, opts HookOptions) error {
	var state ociHookState
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&state); err != nil {
		return fmt.Errorf("decode OCI hook state from stdin: %w", err)
	}
	bundle := cleanAbsPath(strings.TrimSpace(state.Bundle))
	if err := validateHostPath(bundle); err != nil {
		return fmt.Errorf("invalid OCI hook bundle path %q: %w", state.Bundle, err)
	}
	rootfs, ownerUID, ownerGID, err := resolveBundleConfig(bundle)
	if err != nil {
		return err
	}
	return assembleRootfs(bundle, rootfs, opts, ownerUID, ownerGID)
}

// resolveMappedOwner returns the host ID that container ID 0 maps to, or 0
// when there is no non-identity mapping for it.
func resolveMappedOwner(mappings []ociIDMapping) int {
	for _, m := range mappings {
		if m.Size > 0 && m.ContainerID == 0 && m.HostID != 0 && m.HostID <= math.MaxInt32 {
			return int(m.HostID)
		}
	}
	return 0
}

func resolveBundleOwners(cfg *ociConfig) (ownerUID, ownerGID int) {
	return resolveMappedOwner(cfg.Linux.UIDMappings), resolveMappedOwner(cfg.Linux.GIDMappings)
}

func readBundleConfig(bundle string) (ociConfig, error) {
	bundleFD, err := unix.Open(bundle, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return ociConfig{}, fmt.Errorf("open bundle dir %s: %w", bundle, err)
	}
	defer func() { _ = unix.Close(bundleFD) }()

	cfgFD, err := unix.Openat2(bundleFD, "config.json", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return ociConfig{}, fmt.Errorf("open bundle config.json: %w", err)
	}
	cfgFile := os.NewFile(uintptr(cfgFD), "config.json")
	raw, err := io.ReadAll(io.LimitReader(cfgFile, maxBundleConfig))
	_ = cfgFile.Close()
	if err != nil {
		return ociConfig{}, fmt.Errorf("read bundle config.json: %w", err)
	}

	var cfg ociConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return ociConfig{}, fmt.Errorf("parse bundle config.json: %w", err)
	}
	return cfg, nil
}

func resolveBundleConfig(bundle string) (rootfs string, ownerUID, ownerGID int, err error) {
	cfg, err := readBundleConfig(bundle)
	if err != nil {
		return "", 0, 0, err
	}
	rootPath := strings.TrimSpace(cfg.Root.Path)
	if rootPath == "" || HasControlChars(rootPath) {
		return "", 0, 0, errors.New("bundle config.json has invalid root.path")
	}

	if filepath.IsAbs(rootPath) {
		rootfs = filepath.Clean(rootPath)
	} else {
		cleanRel := path.Clean(rootPath)
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, "../") {
			return "", 0, 0, fmt.Errorf("bundle config.json root.path escapes bundle: %q", cfg.Root.Path)
		}
		rootfs = filepath.Join(bundle, cleanRel)
	}
	if err := validateHostPath(rootfs); err != nil {
		return "", 0, 0, fmt.Errorf("invalid resolved rootfs path %q: %w", rootfs, err)
	}
	ownerUID, ownerGID = resolveBundleOwners(&cfg)
	return rootfs, ownerUID, ownerGID, nil
}

// AssembleRootfs pins/resets the persistent rootdisk, optionally resizes /dev/shm,
// mounts the userxattr OverlayFS over the pristine image lowerdir, safely moves
// all direct child mounts of rootfs (including GPU driver mounts and volumes)
// into the merged root, and stacks the merged root onto rootfs for runc's
// subsequent pivot_root.
func AssembleRootfs(bundle, rootfs string, opts HookOptions) error {
	bundle = cleanAbsPath(bundle)
	if err := validateHostPath(bundle); err != nil {
		return fmt.Errorf("invalid bundle path %q: %w", bundle, err)
	}
	ownerUID, ownerGID := 0, 0
	if cfg, err := readBundleConfig(bundle); err == nil {
		ownerUID, ownerGID = resolveBundleOwners(&cfg)
	} else if !errors.Is(err, unix.ENOENT) && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return assembleRootfs(bundle, rootfs, opts, ownerUID, ownerGID)
}

func assembleRootfs(bundle, rootfs string, opts HookOptions, ownerUID, ownerGID int) error {
	rootfs = cleanAbsPath(rootfs)
	if err := validateHostPath(rootfs); err != nil {
		return fmt.Errorf("invalid rootfs path %q: %w", rootfs, err)
	}

	if len(opts.LowerDirs) > maxLowerMounts {
		return fmt.Errorf("too many lowerdirs: %d > %d", len(opts.LowerDirs), maxLowerMounts)
	}
	// Hold O_PATH descriptors for upper/, work/, and every lowerdir and mount
	// through /proc/self/fd so no path can be swapped after validation.
	var fds []int
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	openPath := func(dirFD int, name string) (int, error) {
		fd, err := unix.Openat(dirFD, name, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err == nil {
			fds = append(fds, fd)
		}
		return fd, err
	}
	// Validate and pin every lowerdir before PrepareRootDisk can reset the
	// volume, so a bad lowerdir never costs the user their upper/ data.
	lowerFDs := make([]int, 0, len(opts.LowerDirs))
	lowerIDs := make([]devIno, 0, len(opts.LowerDirs))
	for i, d := range opts.LowerDirs {
		if err := validateRootDiskHostPath(d); err != nil {
			return fmt.Errorf("invalid lowerdir[%d] %q: %w", i, d, err)
		}
		fd, err := openPath(unix.AT_FDCWD, cleanAbsPath(d))
		if err != nil {
			return fmt.Errorf("open lowerdir[%d] %s: %w", i, d, err)
		}
		id := fdDevIno(fd)
		if slices.Contains(lowerIDs, id) {
			return fmt.Errorf("lowerdir[%d] %s is the same directory as another lowerdir", i, d)
		}
		lowerIDs = append(lowerIDs, id)
		lowerFDs = append(lowerFDs, fd)
	}
	if len(lowerIDs) > 0 && validateRootDiskHostPath(opts.RootDisk) == nil {
		if rootFD, err := openPath(unix.AT_FDCWD, cleanAbsPath(opts.RootDisk)); err == nil && slices.Contains(lowerIDs, fdDevIno(rootFD)) {
			return fmt.Errorf("a lowerdir is the same directory as the rootdisk %s", opts.RootDisk)
		}
	}

	if err := validateRootDiskDevice(opts.RootDisk, opts.AllowEmptyDir); err != nil {
		return err
	}

	_, targetFD, metaFD, err := prepareRootDiskLocked(opts.RootDisk, PrepareOptions{
		SubDir:           opts.SubDir,
		ImageRef:         opts.ImageRef,
		ImageDigest:      opts.ImageDigest,
		Reset:            opts.Reset,
		ResetGeneration:  opts.ResetGeneration,
		OnDigestMismatch: opts.OnDigestMismatch,
		OwnerUID:         ownerUID,
		OwnerGID:         ownerGID,
		CleanupBudget:    opts.CleanupBudget,
	})
	if err != nil {
		return err
	}
	fds = append(fds, targetFD)
	unlockMeta := func() {
		if metaFD >= 0 {
			_ = unix.Close(metaFD)
			metaFD = -1
		}
	}
	defer unlockMeta()

	upperFD, err := openPath(targetFD, UpperDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", UpperDir, err)
	}
	workFD, err := openPath(targetFD, WorkDir)
	if err != nil {
		return fmt.Errorf("open %s: %w", WorkDir, err)
	}
	if slices.Contains(lowerIDs, fdDevIno(targetFD)) {
		return fmt.Errorf("a lowerdir is the same directory as the rootdisk target")
	}

	if opts.ShmBytes > 0 {
		if err := resizeShm(rootfs, opts.ShmBytes); err != nil {
			// Non-fatal: keep kubelet's default /dev/shm size if remount is unsupported.
			_, _ = fmt.Fprintf(os.Stderr, "overlay-nri: warning: resize /dev/shm failed: %v\n", err)
		}
	}

	// Make rootfs itself private (non-recursive) so MS_MOVE of its direct child
	// mounts succeeds while preserving any HostToContainer/Bidirectional mount
	// propagation configured on child volumes.
	if err := unix.Mount("", rootfs, "", unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make rootfs private: %w", err)
	}

	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return fmt.Errorf("open /proc/self/mountinfo: %w", err)
	}
	_, children, parseErr := DirectChildMountsFromReader(f, rootfs)
	_ = f.Close()
	if parseErr != nil {
		return parseErr
	}

	// Prevent mounting .overlay-nri-stage from propagating back to the host
	// mount namespace when the bundle's mount is MS_SHARED (e.g. a Pod volume
	// uses Bidirectional propagation). Non-recursive MS_SLAVE only changes the
	// bundle's containing mount, preserving child volume propagation under rootfs.
	if err := makeBundleMountSlave(bundle); err != nil {
		return fmt.Errorf("isolate bundle mount propagation: %w", err)
	}

	bundleFD, err := unix.Open(bundle, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open bundle dir %s: %w", bundle, err)
	}
	stageFD, err := ensureRealDirAt(bundleFD, ".overlay-nri-stage", privateDirMode, false)
	if err != nil {
		_ = unix.Close(bundleFD)
		return fmt.Errorf("create stage dir: %w", err)
	}
	mountErr := unix.Mount("tmpfs", procFDPath(stageFD), "tmpfs",
		unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, stageTmpfsOpts)
	_ = unix.Close(stageFD)
	if mountErr != nil {
		_ = unix.Unlinkat(bundleFD, ".overlay-nri-stage", unix.AT_REMOVEDIR)
		_ = unix.Close(bundleFD)
		return fmt.Errorf("mount stage tmpfs: %w", mountErr)
	}

	stage := filepath.Join(bundle, ".overlay-nri-stage")
	defer func() {
		_ = unix.Unmount(stage, unix.MNT_DETACH)
		_ = os.Remove(stage)
	}()

	// Re-open the newly mounted tmpfs root strictly beneath bundleFD without following symlinks.
	stageMountFD, err := openRealDirAt(bundleFD, ".overlay-nri-stage")
	_ = unix.Close(bundleFD)
	if err != nil {
		return fmt.Errorf("reopen stage dir: %w", err)
	}
	if err := unix.Mount("", procFDPath(stageMountFD), "", unix.MS_PRIVATE, ""); err != nil {
		_ = unix.Close(stageMountFD)
		return fmt.Errorf("make stage private: %w", err)
	}

	if lowerFD, err := ensureRealDirAt(stageMountFD, "lower", 0o755, false); err != nil {
		_ = unix.Close(stageMountFD)
		return fmt.Errorf("create lower dir: %w", err)
	} else {
		_ = unix.Close(lowerFD)
	}
	extraNames := make([]string, len(lowerFDs))
	for i := range lowerFDs {
		extraName := fmt.Sprintf("lower-extra-%d", i)
		extraFD, err := ensureRealDirAt(stageMountFD, extraName, 0o755, false)
		if err != nil {
			_ = unix.Close(stageMountFD)
			return fmt.Errorf("create %s dir: %w", extraName, err)
		}
		_ = unix.Close(extraFD)
		extraNames[i] = extraName
	}
	if mergedFDInit, err := ensureRealDirAt(stageMountFD, "merged", 0o755, false); err != nil {
		_ = unix.Close(stageMountFD)
		return fmt.Errorf("create merged dir: %w", err)
	} else {
		_ = unix.Close(mergedFDInit)
	}
	_ = unix.Close(stageMountFD)

	lower := filepath.Join(stage, "lower")
	merged := filepath.Join(stage, "merged")

	// Extra lower layers stack above the container base image in argument order
	// (extra0:extra1:...:base) so upperdir copy-up remains isolated from all lowers.
	lowerLayers := make([]string, 0, len(lowerFDs)+1)
	for i, fd := range lowerFDs {
		extraMount := filepath.Join(stage, extraNames[i])
		if err := unix.Mount(procFDPath(fd), extraMount, "", unix.MS_BIND, ""); err != nil {
			return fmt.Errorf("bind lowerdir[%d] %s: %w", i, opts.LowerDirs[i], err)
		}
		if err := unix.Mount("", extraMount, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
			return fmt.Errorf("remount lowerdir[%d] read-only: %w", i, err)
		}
		lowerLayers = append(lowerLayers, escapeOverlayOpt(extraMount))
	}

	// Non-recursive MS_BIND captures only the pristine container base image,
	// excluding /proc, /dev, /sys, /etc/hosts and GPU driver submounts.
	if err := unix.Mount(rootfs, lower, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind rootfs to lower: %w", err)
	}
	if err := unix.Mount("", lower, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
		return fmt.Errorf("remount lower read-only: %w", err)
	}
	lowerLayers = append(lowerLayers, escapeOverlayOpt(lower))

	// userxattr uses user.overlay.* xattrs (readable without CAP_SYS_ADMIN) and
	// requires redirect_dir=nofollow on Linux >= 5.11.
	overlayOpts := fmt.Sprintf(
		"lowerdir=%s,upperdir=%s,workdir=%s,metacopy=off,index=off,redirect_dir=nofollow,userxattr",
		strings.Join(lowerLayers, ":"),
		escapeOverlayOpt(procFDPath(upperFD)),
		escapeOverlayOpt(procFDPath(workFD)),
	)
	if opts.Volatile {
		overlayOpts += ",volatile"
	}
	userNS := ownerUID > 0 || ownerGID > 0
	if err := unix.Mount("overlay", merged, "overlay", 0, overlayOpts); err != nil {
		return classifyOverlayMountError(err, userNS)
	}
	unlockMeta()

	mergedFD, err := unix.Open(merged, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open merged root: %w", err)
	}
	defer func() { _ = unix.Close(mergedFD) }()

	rootfsFD, err := unix.Open(rootfs, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open rootfs: %w", err)
	}
	defer func() { _ = unix.Close(rootfsFD) }()
	prefix := strings.TrimSuffix(rootfs, "/") + "/"
	for _, child := range children {
		rel := strings.TrimPrefix(child.Target, prefix)
		if rel == "" || rel == child.Target {
			continue
		}
		// Resolve the source mountpoint strictly beneath rootfs; mountinfo
		// targets are symlink-free real paths.
		srcFD, err := unix.Openat2(rootfsFD, rel, &unix.OpenHow{
			Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
			Resolve: resolveBeneathNoSymlink | unix.RESOLVE_NO_MAGICLINKS,
		})
		if err != nil {
			return fmt.Errorf("open child mount %s: %w", child.Target, err)
		}
		var st unix.Stat_t
		if err := unix.Fstat(srcFD, &st); err != nil {
			_ = unix.Close(srcFD)
			return fmt.Errorf("stat child mount %s: %w", child.Target, err)
		}
		targetFD, targetErr := ensureMountTargetAt(mergedFD, rel, st.Mode&unix.S_IFMT == unix.S_IFDIR)
		if targetErr != nil {
			_ = unix.Close(srcFD)
			return fmt.Errorf("prepare mount target %s: %w", rel, targetErr)
		}
		moveErr := unix.Mount(procFDPath(srcFD), procFDPath(targetFD), "", unix.MS_MOVE, "")
		_ = unix.Close(targetFD)
		_ = unix.Close(srcFD)
		if moveErr != nil {
			return fmt.Errorf("move mount %s: %w", child.Target, moveErr)
		}
	}

	// Stack merged overlay root on top of rootfs; runc's subsequent pivot_root
	// opens rootfs by path and pivots directly into this merged overlay.
	if err := unix.Mount(merged, rootfs, "", unix.MS_MOVE, ""); err != nil {
		return fmt.Errorf("move merged overlay onto rootfs: %w", err)
	}
	return nil
}

// ensureMountTargetAt opens (creating if absent) the mountpoint at rel strictly
// inside mergedFD. Parent path resolution uses RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS
// so legitimate container symlinks (such as Ubuntu usrmerge /lib -> usr/lib and
// /var/run -> /run) work while making escape from mergedFD mathematically impossible.
// Any symlink or mismatched node at the final segment itself is unlinked and replaced.
func ensureMountTargetAt(mergedFD int, rel string, isDir bool) (int, error) {
	cleanRel := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleanRel == "" || cleanRel == "." {
		return -1, fmt.Errorf("invalid relative mount target %q", rel)
	}

	// Fast path: mountpoint already exists inside merged (e.g. from lower image)
	// with matching dir/non-dir kind and is not a symlink — avoids copy-up bloat.
	if fd, err := unix.Openat2(mergedFD, cleanRel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: resolveInRootSafe,
	}); err == nil {
		if matchesMountKind(fd, isDir) {
			return fd, nil
		}
		_ = unix.Close(fd)
	}

	parentRel := path.Dir(cleanRel)
	base := path.Base(cleanRel)
	parentFD, err := ensureDirInRoot(mergedFD, parentRel)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(parentFD) }()

	// Remove any conflicting symlink or wrong-kind node at the final segment.
	var st unix.Stat_t
	if statErr := unix.Fstatat(parentFD, base, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil {
		ft := st.Mode & unix.S_IFMT
		if ft == unix.S_IFLNK || (ft == unix.S_IFDIR) != isDir {
			if err := removeTreeAt(parentFD, base, time.Time{}); err != nil {
				return -1, fmt.Errorf("replace conflicting entry %s: %w", cleanRel, err)
			}
		}
	}

	if isDir {
		if err := unix.Mkdirat(parentFD, base, 0o755); err != nil && !errors.Is(err, unix.EEXIST) {
			return -1, fmt.Errorf("mkdir %s: %w", cleanRel, err)
		}
	} else {
		f, err := unix.Openat2(parentFD, base, &unix.OpenHow{
			Flags:   unix.O_CREAT | unix.O_EXCL | unix.O_WRONLY | unix.O_CLOEXEC,
			Mode:    0o644,
			Resolve: resolveBeneathNoSymlink,
		})
		if err == nil {
			_ = unix.Close(f)
		} else if !errors.Is(err, unix.EEXIST) {
			return -1, fmt.Errorf("create placeholder %s: %w", cleanRel, err)
		}
	}

	fd, err := unix.Openat2(parentFD, base, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return -1, err
	}
	if !matchesMountKind(fd, isDir) {
		_ = unix.Close(fd)
		return -1, fmt.Errorf("mount target %s changed kind concurrently", cleanRel)
	}
	return fd, nil
}

func matchesMountKind(fd int, isDir bool) bool {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return false
	}
	ft := st.Mode & unix.S_IFMT
	return ft != unix.S_IFLNK && (ft == unix.S_IFDIR) == isDir
}

// ensureDirInRoot opens or creates dirRel strictly inside rootFD using
// RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS so symlinks never escape rootFD.
func ensureDirInRoot(rootFD int, dirRel string) (int, error) {
	if dirRel == "" || dirRel == "." || dirRel == "/" {
		return unix.Openat2(rootFD, ".", &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: resolveInRootSafe,
		})
	}
	if fd, err := unix.Openat2(rootFD, dirRel, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveInRootSafe,
	}); err == nil {
		return fd, nil
	}

	curFD, err := unix.Openat2(rootFD, ".", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveInRootSafe,
	})
	if err != nil {
		return -1, err
	}

	built := ""
	for seg := range strings.SplitSeq(strings.Trim(dirRel, "/"), "/") {
		if seg == "" || seg == "." {
			continue
		}
		if built == "" {
			built = seg
		} else {
			built = built + "/" + seg
		}
		nextFD, openErr := unix.Openat2(rootFD, built, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: resolveInRootSafe,
		})
		if openErr == nil {
			_ = unix.Close(curFD)
			curFD = nextFD
			continue
		}
		// If a broken symlink or non-dir blocks creation, remove it safely inside curFD.
		var st unix.Stat_t
		if statErr := unix.Fstatat(curFD, seg, &st, unix.AT_SYMLINK_NOFOLLOW); statErr == nil &&
			st.Mode&unix.S_IFMT != unix.S_IFDIR {
			if rmErr := unix.Unlinkat(curFD, seg, 0); rmErr != nil {
				_ = unix.Close(curFD)
				return -1, rmErr
			}
		}
		if mkErr := unix.Mkdirat(curFD, seg, 0o755); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			_ = unix.Close(curFD)
			return -1, mkErr
		}
		nextFD, openErr = unix.Openat2(rootFD, built, &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: resolveInRootSafe,
		})
		if openErr != nil {
			_ = unix.Close(curFD)
			return -1, openErr
		}
		_ = unix.Close(curFD)
		curFD = nextFD
	}
	return curFD, nil
}

// resizeShm opens dev/shm strictly beneath rootfs without following symlinks so a
// malicious symlink in a container image can never redirect a tmpfs remount.
func resizeShm(rootfs string, targetBytes int64) error {
	rootfsFD, err := unix.Open(rootfs, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open rootfs %s: %w", rootfs, err)
	}
	defer func() { _ = unix.Close(rootfsFD) }()

	shmFD, err := unix.Openat2(rootfsFD, "dev/shm", &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return fmt.Errorf("open dev/shm: %w", err)
	}
	defer func() { _ = unix.Close(shmFD) }()

	var st unix.Statfs_t
	if err := unix.Fstatfs(shmFD, &st); err != nil {
		return fmt.Errorf("fstatfs dev/shm: %w", err)
	}
	if st.Type != unix.TMPFS_MAGIC {
		return nil
	}
	current := int64(st.Blocks) * int64(st.Bsize) //nolint:unconvert
	if targetBytes <= 0 || targetBytes == current {
		return nil
	}
	flags := uintptr(st.Flags)&shmKeptFlags | unix.MS_REMOUNT
	shmProcPath := procFDPath(shmFD)
	if err := unix.Mount("", shmProcPath, "", flags, fmt.Sprintf("size=%d", targetBytes)); err != nil {
		return fmt.Errorf("remount dev/shm size=%d: %w", targetBytes, err)
	}
	return nil
}

func validateRootDiskDevice(rootDisk string, allowEmptyDir bool) error {
	if err := validateRootDiskHostPath(rootDisk); err != nil {
		return fmt.Errorf("invalid rootdisk path %q: %w", rootDisk, err)
	}
	cleanRoot := cleanAbsPath(rootDisk)
	// Enforce O_NOFOLLOW on the final path component (matching openTargetDir and
	// lowerdir) so nodes where /var or /var/lib/kubelet is an administrator
	// symlink continue to work while symlinks at cleanRoot itself are rejected.
	fd, err := unix.Open(cleanRoot, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open rootdisk %s: %w", cleanRoot, err)
	}
	defer func() { _ = unix.Close(fd) }()

	var diskSt unix.Stat_t
	if err := unix.Fstat(fd, &diskSt); err != nil {
		return fmt.Errorf("stat rootdisk %s: %w", cleanRoot, err)
	}
	if diskSt.Mode&unix.S_IFMT != unix.S_IFDIR {
		return fmt.Errorf("rootdisk %s is not a directory", cleanRoot)
	}

	if !allowEmptyDir {
		var hostRootSt unix.Stat_t
		if err := unix.Stat("/", &hostRootSt); err != nil {
			return fmt.Errorf("stat host root '/': %w", err)
		}
		if diskSt.Dev == hostRootSt.Dev {
			return fmt.Errorf("refusing rootdisk %s on host root filesystem (dev=%d); use a dedicated volume or enable --allow-emptydir", cleanRoot, diskSt.Dev)
		}
		isMount, supported, err := isFDMountRoot(fd)
		if err != nil {
			return fmt.Errorf("statx rootdisk %s: %w", cleanRoot, err)
		}
		if supported && !isMount {
			return fmt.Errorf("refusing non-mountpoint rootdisk %s; use a dedicated mounted volume or enable --allow-emptydir", cleanRoot)
		}
	}
	return nil
}

func isFDMountRoot(fd int) (isMount, supported bool, err error) {
	var sx unix.Statx_t
	err = unix.Statx(fd, "", unix.AT_EMPTY_PATH|unix.AT_SYMLINK_NOFOLLOW|unix.AT_STATX_DONT_SYNC, unix.STATX_BASIC_STATS, &sx)
	if err != nil {
		if errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) {
			return false, false, nil
		}
		return false, false, err
	}
	if sx.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return false, false, nil
	}
	return sx.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0, true, nil
}

func makeBundleMountSlave(bundle string) error {
	err := unix.Mount("", bundle, "", unix.MS_SLAVE, "")
	if err == nil {
		return nil
	}
	if !errors.Is(err, unix.EINVAL) {
		return err
	}
	f, openErr := os.Open("/proc/self/mountinfo")
	if openErr != nil {
		return fmt.Errorf("open /proc/self/mountinfo: %w", openErr)
	}
	mountPoint, parseErr := MountPointForPathFromReader(f, bundle)
	_ = f.Close()
	if parseErr != nil {
		return parseErr
	}
	return unix.Mount("", mountPoint, "", unix.MS_SLAVE, "")
}

var overlayOptEscaper = strings.NewReplacer(`\`, `\\`, `,`, `\,`, `:`, `\:`)

func escapeOverlayOpt(p string) string {
	return overlayOptEscaper.Replace(p)
}

func classifyOverlayMountError(err error, userNS bool) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, unix.EINVAL), errors.Is(err, unix.EOPNOTSUPP):
		if userNS {
			return fmt.Errorf("mount overlayfs: %w (hint: userxattr requires Linux >= 5.11, hostUsers: false / user namespace support requires Linux >= 6.3, and the backing rootdisk filesystem must support d_type/ftype=1 and user.* xattrs; if volatile was previously mounted, Linux marks work/incompat/volatile/dirty permanently even after a clean unmount—advance reset-generation or set reset=true before remounting)", err)
		}
		return fmt.Errorf("mount overlayfs: %w (hint: userxattr requires Linux >= 5.11 and the backing rootdisk filesystem must support d_type/ftype=1 and user.* xattrs; if volatile was previously mounted, Linux marks work/incompat/volatile/dirty permanently even after a clean unmount—advance reset-generation or set reset=true before remounting)", err)
	case errors.Is(err, unix.ENOSPC):
		return fmt.Errorf("mount overlayfs: %w (rootdisk filesystem is out of disk space or inodes)", err)
	case errors.Is(err, unix.EROFS):
		return fmt.Errorf("mount overlayfs: %w (rootdisk filesystem is mounted read-only)", err)
	default:
		return fmt.Errorf("mount overlayfs: %w", err)
	}
}
