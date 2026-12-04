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
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

const shmKeptFlags = unix.MS_RDONLY | unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC |
	unix.MS_SYNCHRONOUS | unix.MS_MANDLOCK | unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME

// ociHookState is the subset of OCI Runtime Spec State JSON sent on stdin.
type ociHookState struct {
	Bundle string `json:"bundle"`
}

// ociConfig is the subset of <bundle>/config.json needed to locate rootfs.
type ociConfig struct {
	Root struct {
		Path string `json:"path"`
	} `json:"root"`
}

// RunOCIHook executes the OCI CreateContainer hook inside the container's mount
// namespace right before runc runs pivot_root, finalizeRootfs and Seccomp setup.
func RunOCIHook(stdin io.Reader, opts HookOptions) error {
	var state ociHookState
	if err := json.NewDecoder(io.LimitReader(stdin, 1<<20)).Decode(&state); err != nil {
		return fmt.Errorf("decode OCI hook state from stdin: %w", err)
	}
	if state.Bundle == "" {
		return errors.New("OCI hook state has empty bundle path")
	}
	rootfs, err := resolveBundleRootfs(state.Bundle)
	if err != nil {
		return err
	}
	return AssembleRootfs(state.Bundle, rootfs, opts)
}

func resolveBundleRootfs(bundle string) (string, error) {
	raw, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		return "", fmt.Errorf("read bundle config.json: %w", err)
	}
	var cfg ociConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return "", fmt.Errorf("parse bundle config.json: %w", err)
	}
	if cfg.Root.Path == "" {
		return "", errors.New("bundle config.json has empty root.path")
	}
	if filepath.IsAbs(cfg.Root.Path) {
		return filepath.Clean(cfg.Root.Path), nil
	}
	return filepath.Join(bundle, cfg.Root.Path), nil
}

// AssembleRootfs pins/resets the persistent rootdisk, optionally resizes /dev/shm,
// mounts the userxattr OverlayFS over the pristine image lowerdir, safely moves
// all direct child mounts of rootfs (including GPU driver mounts and volumes)
// into the merged root, and stacks the merged root onto rootfs for runc's
// subsequent pivot_root.
func AssembleRootfs(bundle, rootfs string, opts HookOptions) error {
	if _, err := PrepareRootDisk(opts.RootDisk, opts.ImageRef, opts.ImageDigest, opts.Reset); err != nil {
		return err
	}

	if opts.ShmBytes > 0 {
		if err := resizeShm(filepath.Join(rootfs, "dev/shm"), opts.ShmBytes); err != nil {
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
	entries, parseErr := ParseMountInfo(f)
	_ = f.Close()
	if parseErr != nil {
		return parseErr
	}
	_, children, err := DirectChildMounts(entries, rootfs)
	if err != nil {
		return err
	}

	stage := filepath.Join(bundle, ".overlay-nri-stage")
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return fmt.Errorf("create stage dir: %w", err)
	}
	if err := unix.Mount("tmpfs", stage, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=16m"); err != nil {
		return fmt.Errorf("mount stage tmpfs: %w", err)
	}
	defer func() {
		_ = unix.Unmount(stage, unix.MNT_DETACH)
		_ = os.Remove(stage)
	}()
	if err := unix.Mount("", stage, "", unix.MS_PRIVATE, ""); err != nil {
		return fmt.Errorf("make stage private: %w", err)
	}

	lower := filepath.Join(stage, "lower")
	merged := filepath.Join(stage, "merged")
	if err := os.Mkdir(lower, 0o755); err != nil {
		return fmt.Errorf("create lower dir: %w", err)
	}
	if err := os.Mkdir(merged, 0o755); err != nil {
		return fmt.Errorf("create merged dir: %w", err)
	}

	// Non-recursive MS_BIND captures only the pristine container base image,
	// excluding /proc, /dev, /sys, /etc/hosts and GPU driver submounts.
	if err := unix.Mount(rootfs, lower, "", unix.MS_BIND, ""); err != nil {
		return fmt.Errorf("bind rootfs to lower: %w", err)
	}
	if err := unix.Mount("", lower, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
		return fmt.Errorf("remount lower read-only: %w", err)
	}

	// userxattr uses user.overlay.* xattrs (readable without CAP_SYS_ADMIN) and
	// requires redirect_dir=nofollow on Linux >= 5.11.
	overlayOpts := fmt.Sprintf(
		"lowerdir=%s,upperdir=%s,workdir=%s,metacopy=off,index=off,redirect_dir=nofollow,userxattr",
		escapeOverlayOpt(lower),
		escapeOverlayOpt(filepath.Join(opts.RootDisk, UpperDir)),
		escapeOverlayOpt(filepath.Join(opts.RootDisk, WorkDir)),
	)
	if err := unix.Mount("overlay", merged, "overlay", 0, overlayOpts); err != nil {
		return fmt.Errorf("mount overlayfs: %w", err)
	}

	mergedFD, err := unix.Open(merged, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("open merged root: %w", err)
	}
	defer func() { _ = unix.Close(mergedFD) }()

	prefix := strings.TrimSuffix(rootfs, "/") + "/"
	for _, child := range children {
		rel := strings.TrimPrefix(child.Target, prefix)
		if rel == "" || rel == child.Target {
			continue
		}
		srcInfo, statErr := os.Lstat(child.Target)
		if statErr != nil {
			return fmt.Errorf("stat child mount %s: %w", child.Target, statErr)
		}
		targetFD, targetErr := ensureMountTargetAt(mergedFD, rel, srcInfo.IsDir())
		if targetErr != nil {
			return fmt.Errorf("prepare mount target %s: %w", rel, targetErr)
		}
		moveErr := unix.Mount(child.Target, fmt.Sprintf("/proc/self/fd/%d", targetFD), "", unix.MS_MOVE, "")
		_ = unix.Close(targetFD)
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
// inside mergedFD. Parent path resolution uses RESOLVE_IN_ROOT so legitimate
// container symlinks (such as Ubuntu usrmerge /lib -> usr/lib and /var/run -> /run)
// work while making escape from mergedFD mathematically impossible. Any symlink
// or mismatched node at the final segment itself is unlinked and replaced.
func ensureMountTargetAt(mergedFD int, rel string, isDir bool) (int, error) {
	cleanRel := strings.TrimPrefix(path.Clean("/"+rel), "/")
	if cleanRel == "" || cleanRel == "." {
		return -1, fmt.Errorf("invalid relative mount target %q", rel)
	}

	// Fast path: mountpoint already exists inside merged (e.g. from lower image)
	// with matching dir/non-dir kind and is not a symlink — avoids copy-up bloat.
	if fd, err := unix.Openat2(mergedFD, cleanRel, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT,
	}); err == nil {
		var st unix.Stat_t
		if fstatErr := unix.Fstat(fd, &st); fstatErr == nil {
			ft := st.Mode & unix.S_IFMT
			if ft != unix.S_IFLNK && (ft == unix.S_IFDIR) == isDir {
				return fd, nil
			}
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
			if err := removeEntryAt(parentFD, base); err != nil {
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

	return unix.Openat2(parentFD, base, &unix.OpenHow{
		Flags:   unix.O_PATH | unix.O_NOFOLLOW | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
}

// ensureDirInRoot opens or creates dirRel strictly inside rootFD using
// RESOLVE_IN_ROOT so symlinks never escape rootFD.
func ensureDirInRoot(rootFD int, dirRel string) (int, error) {
	if dirRel == "" || dirRel == "." || dirRel == "/" {
		return unix.Openat2(rootFD, ".", &unix.OpenHow{
			Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
			Resolve: unix.RESOLVE_IN_ROOT,
		})
	}
	if fd, err := unix.Openat2(rootFD, dirRel, &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT,
	}); err == nil {
		return fd, nil
	}

	curFD, err := unix.Openat2(rootFD, ".", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: unix.RESOLVE_IN_ROOT,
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
			Resolve: unix.RESOLVE_IN_ROOT,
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
			Resolve: unix.RESOLVE_IN_ROOT,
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

func resizeShm(shmPath string, targetBytes int64) error {
	var st unix.Statfs_t
	if err := unix.Statfs(shmPath, &st); err != nil {
		return fmt.Errorf("statfs %s: %w", shmPath, err)
	}
	if st.Type != unix.TMPFS_MAGIC {
		return nil
	}
	current := int64(st.Blocks) * int64(st.Bsize) //nolint:unconvert
	if targetBytes <= 0 || targetBytes == current {
		return nil
	}
	flags := uintptr(st.Flags)&shmKeptFlags | unix.MS_REMOUNT
	if err := unix.Mount("", shmPath, "", flags, fmt.Sprintf("size=%d", targetBytes)); err != nil {
		return fmt.Errorf("remount %s size=%d: %w", shmPath, targetBytes, err)
	}
	return nil
}

var overlayOptEscaper = strings.NewReplacer(`\`, `\\`, `,`, `\,`, `:`, `\:`)

func escapeOverlayOpt(p string) string {
	return overlayOptEscaper.Replace(p)
}
