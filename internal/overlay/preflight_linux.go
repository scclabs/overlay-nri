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
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const (
	preflightStatusOK   = "ok"
	preflightStatusWarn = "warn"
	preflightStatusFail = "fail"
)

// RunPreflight checks host kernel version, openat2 confinement support,
// OverlayFS registration, userxattr mount capability, and optional NRI socket
// and hook binary readiness.
func RunPreflight(socketPath, hookPath string) PreflightReport {
	var report PreflightReport

	kernelCheck, release := checkKernelVersion()
	report.Kernel = release
	report.Checks = append(report.Checks,
		kernelCheck,
		checkOpenat2(),
		checkOverlayFSProc(),
		checkUserxattrMountProbe(),
	)

	if socketPath != "" {
		report.Checks = append(report.Checks, checkNRISocket(socketPath))
	}
	if hookPath != "" {
		report.Checks = append(report.Checks, checkHookBinary(hookPath))
	}

	report.OK = true
	for _, c := range report.Checks {
		if c.Status == preflightStatusFail {
			report.OK = false
			break
		}
	}
	return report
}

func checkKernelVersion() (PreflightCheck, string) {
	var uts unix.Utsname
	if err := unix.Uname(&uts); err != nil {
		return PreflightCheck{
			Name:   "kernel",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("uname failed: %v", err),
		}, ""
	}
	release := cstrToString(uts.Release[:])
	major, minor, ok := parseKernelMajorMinor(release)
	if !ok {
		return PreflightCheck{
			Name:   "kernel",
			Status: preflightStatusWarn,
			Detail: fmt.Sprintf("could not parse kernel version %q (requires >= 5.11 for userxattr, >= 6.3 for hostUsers: false)", release),
		}, release
	}
	if major < 5 || (major == 5 && minor < 11) {
		return PreflightCheck{
			Name:   "kernel",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("kernel %s is below 5.11 (userxattr OverlayFS requires Linux >= 5.11)", release),
		}, release
	}
	if major < 6 || (major == 6 && minor < 3) {
		return PreflightCheck{
			Name:   "kernel",
			Status: preflightStatusOK,
			Detail: fmt.Sprintf("kernel %s >= 5.11 (userxattr supported; note Linux >= 6.3 is required for hostUsers: false user namespaces)", release),
		}, release
	}
	return PreflightCheck{
		Name:   "kernel",
		Status: preflightStatusOK,
		Detail: fmt.Sprintf("kernel %s >= 6.3 (userxattr and hostUsers: false supported)", release),
	}, release
}

func cstrToString(b []byte) string {
	if idx := bytes.IndexByte(b, 0); idx >= 0 {
		return string(b[:idx])
	}
	return string(b)
}

func parseKernelMajorMinor(release string) (major, minor int, ok bool) {
	release = strings.TrimSpace(release)
	dot1 := strings.IndexByte(release, '.')
	if dot1 <= 0 {
		return 0, 0, false
	}
	var err error
	major, err = strconv.Atoi(release[:dot1])
	if err != nil || major < 0 {
		return 0, 0, false
	}
	rest := release[dot1+1:]
	end := 0
	for end < len(rest) && rest[end] >= '0' && rest[end] <= '9' {
		end++
	}
	if end == 0 {
		return 0, 0, false
	}
	minor, err = strconv.Atoi(rest[:end])
	if err != nil || minor < 0 {
		return 0, 0, false
	}
	return major, minor, true
}

func checkOpenat2() PreflightCheck {
	rootFD, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return PreflightCheck{
			Name:   "openat2",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("open / failed: %v", err),
		}
	}
	defer func() { _ = unix.Close(rootFD) }()

	fd, err := unix.Openat2(rootFD, ".", &unix.OpenHow{
		Flags:   unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC,
		Resolve: resolveBeneathNoSymlink,
	})
	if err != nil {
		return PreflightCheck{
			Name:   "openat2",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) on / failed: %v", err),
		}
	}
	_ = unix.Close(fd)
	return PreflightCheck{
		Name:   "openat2",
		Status: preflightStatusOK,
		Detail: "openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS) supported on /",
	}
}

func hasOverlayFilesystem(data []byte) bool {
	for line := range strings.SplitSeq(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && fields[len(fields)-1] == "overlay" {
			return true
		}
	}
	return false
}

func checkOverlayFSProc() PreflightCheck {
	data, err := os.ReadFile("/proc/filesystems")
	if err != nil {
		return PreflightCheck{
			Name:   "overlayfs",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("read /proc/filesystems failed: %v", err),
		}
	}
	if !hasOverlayFilesystem(data) {
		return PreflightCheck{
			Name:   "overlayfs",
			Status: preflightStatusFail,
			Detail: "overlay filesystem not listed in /proc/filesystems",
		}
	}
	return PreflightCheck{
		Name:   "overlayfs",
		Status: preflightStatusOK,
		Detail: "overlay filesystem registered in /proc/filesystems",
	}
}

func probeSupportsUserXattr(dir string) (bool, error) {
	const probeAttr = "user.overlay_probe"
	err := unix.Setxattr(dir, probeAttr, []byte("1"), 0)
	if err == nil {
		_ = unix.Removexattr(dir, probeAttr)
		return true, nil
	}
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTSUP) {
		return false, nil
	}
	return false, err
}

func checkUserxattrMountProbe() PreflightCheck {
	if os.Geteuid() != 0 {
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusOK,
			Detail: "skipped live userxattr mount probe (requires euid=0 / CAP_SYS_ADMIN)",
		}
	}

	tmpDir, err := os.MkdirTemp("", "overlay-nri-preflight-*")
	if err != nil {
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("create temp probe dir: %v", err),
		}
	}
	defer func() { _ = os.RemoveAll(tmpDir) }()

	if err := unix.Mount("tmpfs", tmpDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=64k,nr_inodes=64"); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			return PreflightCheck{
				Name:   "userxattr",
				Status: preflightStatusOK,
				Detail: fmt.Sprintf("skipped live userxattr mount probe without CAP_SYS_ADMIN: %v", err),
			}
		}
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("mount probe tmpfs: %v", err),
		}
	}
	defer func() { _ = unix.Unmount(tmpDir, unix.MNT_DETACH) }()
	_ = unix.Mount("", tmpDir, "", unix.MS_PRIVATE, "")

	merged := filepath.Join(tmpDir, "merged")
	if err := os.Mkdir(merged, 0o755); err != nil {
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("create probe merged dir: %v", err),
		}
	}

	// Linux 5.11-6.5 supports OverlayFS userxattr on ext4/xfs, but tmpfs only
	// gained user.* xattr support in Linux 6.6. Fall back to /var/tmp on disk
	// for lower/upper/work while keeping merged inside the private tmpfs.
	backingDir := tmpDir
	tmpfsXattr, err := probeSupportsUserXattr(tmpDir)
	if err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			return PreflightCheck{
				Name:   "userxattr",
				Status: preflightStatusOK,
				Detail: fmt.Sprintf("skipped live userxattr mount probe without privilege: %v", err),
			}
		}
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("probe user.* xattr on tmpfs: %v", err),
		}
	}
	if !tmpfsXattr {
		diskDir, diskErr := os.MkdirTemp("/var/tmp", "overlay-nri-preflight-*")
		if diskErr != nil {
			return PreflightCheck{
				Name:   "userxattr",
				Status: preflightStatusFail,
				Detail: fmt.Sprintf("tmpfs lacks user.* xattrs and creating /var/tmp probe dir failed: %v", diskErr),
			}
		}
		defer func() { _ = os.RemoveAll(diskDir) }()
		backingDir = diskDir
	}

	for _, sub := range []string{"lower", "upper", "work"} {
		if err := os.Mkdir(filepath.Join(backingDir, sub), 0o755); err != nil {
			return PreflightCheck{
				Name:   "userxattr",
				Status: preflightStatusFail,
				Detail: fmt.Sprintf("create probe %s dir: %v", sub, err),
			}
		}
	}

	opts := fmt.Sprintf(
		"lowerdir=%s,upperdir=%s,workdir=%s,metacopy=off,index=off,redirect_dir=nofollow,userxattr",
		escapeOverlayOpt(filepath.Join(backingDir, "lower")),
		escapeOverlayOpt(filepath.Join(backingDir, "upper")),
		escapeOverlayOpt(filepath.Join(backingDir, "work")),
	)
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		if errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES) {
			return PreflightCheck{
				Name:   "userxattr",
				Status: preflightStatusOK,
				Detail: fmt.Sprintf("skipped live userxattr mount probe without CAP_SYS_ADMIN: %v", err),
			}
		}
		return PreflightCheck{
			Name:   "userxattr",
			Status: preflightStatusFail,
			Detail: classifyOverlayMountError(err, false).Error(),
		}
	}
	_ = unix.Unmount(merged, unix.MNT_DETACH)
	return PreflightCheck{
		Name:   "userxattr",
		Status: preflightStatusOK,
		Detail: "overlayfs userxattr mount probe succeeded",
	}
}

func checkNRISocket(socketPath string) PreflightCheck {
	if err := validateHostPath(cleanAbsPath(socketPath)); err != nil {
		return PreflightCheck{
			Name:   "nri_socket",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("invalid NRI socket path %q: %v", socketPath, err),
		}
	}
	fi, err := os.Lstat(socketPath)
	if err != nil {
		return PreflightCheck{
			Name:   "nri_socket",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("NRI socket %s not accessible: %v", socketPath, err),
		}
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return PreflightCheck{
			Name:   "nri_socket",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("%s is not a unix socket (mode=%s)", socketPath, fi.Mode()),
		}
	}
	return PreflightCheck{
		Name:   "nri_socket",
		Status: preflightStatusOK,
		Detail: fmt.Sprintf("NRI socket %s ready", socketPath),
	}
}

func checkHookBinary(hookPath string) PreflightCheck {
	if err := validateHostPath(cleanAbsPath(hookPath)); err != nil {
		return PreflightCheck{
			Name:   "hook_binary",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("invalid hook path %q: %v", hookPath, err),
		}
	}
	fi, err := os.Lstat(hookPath)
	if err == nil {
		if !fi.Mode().IsRegular() {
			return PreflightCheck{
				Name:   "hook_binary",
				Status: preflightStatusFail,
				Detail: fmt.Sprintf("hook path %s exists but is not a regular file (mode=%s)", hookPath, fi.Mode()),
			}
		}
		if fi.Mode().Perm()&0o111 == 0 {
			return PreflightCheck{
				Name:   "hook_binary",
				Status: preflightStatusFail,
				Detail: fmt.Sprintf("hook binary %s is not executable (mode=%#o)", hookPath, fi.Mode().Perm()),
			}
		}
		return PreflightCheck{
			Name:   "hook_binary",
			Status: preflightStatusOK,
			Detail: fmt.Sprintf("hook binary %s is regular and executable", hookPath),
		}
	}
	if !errors.Is(err, os.ErrNotExist) {
		return PreflightCheck{
			Name:   "hook_binary",
			Status: preflightStatusFail,
			Detail: fmt.Sprintf("stat hook binary %s: %v", hookPath, err),
		}
	}

	parent := filepath.Dir(hookPath)
	writable, checkErr := isNearestExistingDirWritable(parent)
	if writable {
		return PreflightCheck{
			Name:   "hook_binary",
			Status: preflightStatusWarn,
			Detail: fmt.Sprintf("hook binary %s not installed yet; parent %s is writable", hookPath, parent),
		}
	}
	return PreflightCheck{
		Name:   "hook_binary",
		Status: preflightStatusFail,
		Detail: fmt.Sprintf("hook binary %s missing and parent %s not writable: %v", hookPath, parent, checkErr),
	}
}

func isNearestExistingDirWritable(dir string) (bool, error) {
	cur := filepath.Clean(dir)
	for {
		fi, err := os.Stat(cur)
		if err == nil {
			if !fi.IsDir() {
				return false, fmt.Errorf("%s is not a directory", cur)
			}
			if accErr := unix.Access(cur, unix.W_OK|unix.X_OK); accErr != nil {
				return false, accErr
			}
			return true, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return false, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false, err
		}
		cur = parent
	}
}
