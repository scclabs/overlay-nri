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
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("requires root privileges for mount/xattr tests")
	}
}

func mountTmpfs(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := unix.Mount("tmpfs", dir, "tmpfs", 0, "size=32m"); err != nil {
		t.Fatalf("mount tmpfs on %s: %v", dir, err)
	}
	t.Cleanup(func() {
		_ = unix.Unmount(dir, unix.MNT_DETACH)
	})
}

func prep(root, image, digest string, reset bool) (BaseImageMeta, error) {
	return PrepareRootDisk(root, PrepareOptions{ImageRef: image, ImageDigest: digest, Reset: reset})
}

func fileMode(t *testing.T, p string) os.FileMode {
	t.Helper()
	fi, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	return fi.Mode().Perm()
}

func openFDCount(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	return len(entries)
}

func TestPrepareRootDiskPinAndReset(t *testing.T) {
	requireRoot(t)

	root := filepath.Join(t.TempDir(), "rootdisk")
	mountTmpfs(t, root)

	// 1. Fresh root disk pins the image digest and records XattrNamespaceUser.
	meta, err := prep(root, "ubuntu:24.04", "sha256:aaa", false)
	if err != nil {
		t.Fatalf("PrepareRootDisk fresh: %v", err)
	}
	if meta.ImageDigest != "sha256:aaa" || meta.XattrNamespace != XattrNamespaceUser {
		t.Fatalf("unexpected fresh meta: %+v", meta)
	}
	// .meta/ and work/ are private; upper/ stays traversable as the container "/".
	if m := fileMode(t, filepath.Join(root, MetaDir)); m != 0o700 {
		t.Fatalf(".meta mode = %#o, want 0700", m)
	}
	if m := fileMode(t, filepath.Join(root, WorkDir)); m != 0o700 {
		t.Fatalf("work mode = %#o, want 0700", m)
	}
	if m := fileMode(t, filepath.Join(root, UpperDir)); m != 0o755 {
		t.Fatalf("upper mode = %#o, want 0755", m)
	}
	if m := fileMode(t, filepath.Join(root, MetaDir, BaseImageFile)); m != 0o600 {
		t.Fatalf("base-image.json mode = %#o, want 0600", m)
	}

	// 2. Pre-existing permissive .meta/ and work/ are tightened.
	for _, d := range []string{MetaDir, WorkDir} {
		if err := os.Chmod(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, UpperDir, "data.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write upper: %v", err)
	}
	if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err != nil {
		t.Fatalf("PrepareRootDisk again: %v", err)
	}
	for _, d := range []string{MetaDir, WorkDir} {
		if m := fileMode(t, filepath.Join(root, d)); m != 0o700 {
			t.Fatalf("%s mode after re-prepare = %#o, want 0700", d, m)
		}
	}

	// 3. Mismatched digest must be refused when upper/ is non-empty.
	if _, err := prep(root, "ubuntu:24.04", "sha256:bbb", false); err == nil {
		t.Fatalf("expected digest mismatch error")
	}
	// A repo@digest reference normalizes to the pinned digest.
	if _, err := prep(root, "ubuntu:24.04", "docker.io/library/ubuntu@sha256:aaa", false); err != nil {
		t.Fatalf("normalized digest rejected: %v", err)
	}

	// 4. Metadata recording an unsupported xattr namespace or corrupt JSON is
	// refused on normal prepare, but recovered by explicit Reset (or advancing
	// ResetGeneration for legacy xattrNamespace).
	metaPath := filepath.Join(root, MetaDir, BaseImageFile)
	good, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(metaPath, []byte(`{"imageRef":"ubuntu:24.04","imageDigest":"sha256:aaa","xattrNamespace":"trusted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err == nil || !strings.Contains(err.Error(), "xattrNamespace") {
		t.Fatalf("expected unsupported xattrNamespace error, got %v", err)
	}
	// Advancing reset-generation recovers a legacy trusted xattrNamespace volume.
	if m, err := PrepareRootDisk(root, PrepareOptions{ImageRef: "ubuntu:24.04", ImageDigest: "sha256:aaa", ResetGeneration: "gen-migrate"}); err != nil || m.XattrNamespace != XattrNamespaceUser {
		t.Fatalf("reset-generation recovery from trusted xattrNamespace failed: meta=%+v err=%v", m, err)
	}
	// Explicit reset recovers corrupt base-image.json, while reset=false refuses it.
	if err := os.WriteFile(metaPath, []byte(`{corrupt`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err == nil {
		t.Fatal("expected corrupt base-image.json error when reset=false")
	}
	if m, err := prep(root, "ubuntu:24.04", "sha256:aaa", true); err != nil || m.XattrNamespace != XattrNamespaceUser {
		t.Fatalf("reset=true recovery from corrupt base-image.json failed: meta=%+v err=%v", m, err)
	}
	if err := os.WriteFile(metaPath, good, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, UpperDir, "data.txt"), []byte("x"), 0o644); err != nil {
		t.Fatalf("rewrite upper: %v", err)
	}

	// 5. Reset handles 0000-mode directories, bumps RebaseCount, pins the new digest.
	lockedDir := filepath.Join(root, UpperDir, "locked")
	if err := os.MkdirAll(filepath.Join(lockedDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir locked: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lockedDir, "sub", "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(lockedDir, "sub"), 0); err != nil {
		t.Fatalf("chmod 0000: %v", err)
	}
	if err := os.Chmod(lockedDir, 0); err != nil {
		t.Fatalf("chmod 0000: %v", err)
	}
	meta, err = prep(root, "ubuntu:24.04", "sha256:bbb", true)
	if err != nil {
		t.Fatalf("PrepareRootDisk reset: %v", err)
	}
	if meta.RebaseCount != 1 || meta.ImageDigest != "sha256:bbb" {
		t.Fatalf("unexpected reset meta: %+v", meta)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if strings.Join(names, ",") != strings.Join([]string{MetaDir, UpperDir, WorkDir}, ",") {
		t.Fatalf("rootdisk entries after reset = %v", names)
	}
	if entries, err := os.ReadDir(filepath.Join(root, UpperDir)); err != nil || len(entries) != 0 {
		t.Fatalf("upper not empty after reset: %v %v", entries, err)
	}
}

func TestPrepareRootDiskRejectsSymlinkEscape(t *testing.T) {
	requireRoot(t)

	root := filepath.Join(t.TempDir(), "rootdisk")
	mountTmpfs(t, root)
	outside := t.TempDir()

	if err := os.Symlink(outside, filepath.Join(root, UpperDir)); err != nil {
		t.Fatalf("symlink upper: %v", err)
	}
	if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err == nil {
		t.Fatalf("expected symlink upper/ to be rejected by RESOLVE_NO_SYMLINKS")
	}
	for _, d := range []string{UpperDir, MetaDir, WorkDir} {
		if err := os.RemoveAll(filepath.Join(root, d)); err != nil {
			t.Fatal(err)
		}
	}
	// A symlinked .meta/ is rejected as well; nothing is written outside.
	if err := os.Symlink(outside, filepath.Join(root, MetaDir)); err != nil {
		t.Fatal(err)
	}
	if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err == nil {
		t.Fatal("expected symlink .meta/ to be rejected")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Fatalf("files written outside rootdisk: %v", entries)
	}
}

func TestAssembleRootfsMountAndSymlinkDefense(t *testing.T) {
	requireRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfs(t, work)
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatalf("make work private: %v", err)
	}

	rootDisk := filepath.Join(work, "rootdisk")
	mountTmpfs(t, rootDisk)

	bundle := filepath.Join(work, "bundle")
	rootfs := filepath.Join(bundle, "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "etc"), 0o755); err != nil {
		t.Fatalf("mkdir rootfs: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rootfs, "usr/lib"), 0o755); err != nil {
		t.Fatalf("mkdir usr/lib: %v", err)
	}
	if err := os.Symlink("usr/lib", filepath.Join(rootfs, "lib")); err != nil {
		t.Fatalf("symlink usrmerge /lib: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "etc/base.txt"), []byte("from-base"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}

	// Make rootfs a mountpoint (like containerd/runc prepareRootfs).
	if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		t.Fatalf("bind mount rootfs: %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Unmount(rootfs, unix.MNT_DETACH)
	})

	// Simulate /dev tmpfs with /dev/shm submount and /etc/hosts file bind mount.
	devDir := filepath.Join(rootfs, "dev")
	if err := os.MkdirAll(devDir, 0o755); err != nil {
		t.Fatalf("mkdir dev: %v", err)
	}
	if err := unix.Mount("tmpfs", devDir, "tmpfs", 0, "size=4m"); err != nil {
		t.Fatalf("mount dev: %v", err)
	}
	shmDir := filepath.Join(devDir, "shm")
	if err := os.MkdirAll(shmDir, 0o755); err != nil {
		t.Fatalf("mkdir shm: %v", err)
	}
	if err := unix.Mount("tmpfs", shmDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size=64m"); err != nil {
		t.Fatalf("mount shm: %v", err)
	}

	// A mount on /var/cache later shadowed by a mount on /var: both are direct
	// children of rootfs in mountinfo, but only /var is reachable.
	if err := os.MkdirAll(filepath.Join(rootfs, "var/cache"), 0o755); err != nil {
		t.Fatalf("mkdir var/cache: %v", err)
	}
	if err := unix.Mount("tmpfs", filepath.Join(rootfs, "var/cache"), "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount var/cache: %v", err)
	}
	if err := unix.Mount("tmpfs", filepath.Join(rootfs, "var"), "tmpfs", 0, "size=1m"); err != nil {
		t.Fatalf("mount var: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "var/visible.txt"), []byte("var"), 0o644); err != nil {
		t.Fatalf("write var/visible: %v", err)
	}

	hostHosts := filepath.Join(work, "host-hosts")
	if err := os.WriteFile(hostHosts, []byte("127.0.0.1 app\n"), 0o644); err != nil {
		t.Fatalf("write host hosts: %v", err)
	}
	rootfsHosts := filepath.Join(rootfs, "etc/hosts")
	if err := os.WriteFile(rootfsHosts, nil, 0o644); err != nil {
		t.Fatalf("touch rootfs hosts: %v", err)
	}
	if err := unix.Mount(hostHosts, rootfsHosts, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind mount hosts: %v", err)
	}

	// Plant a malicious symlink in upper/etc/hosts -> /etc/shadow before mounting (AC-5).
	if _, err := prep(rootDisk, "ubuntu:24.04", "sha256:aaa", false); err != nil {
		t.Fatalf("pre-prepare: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(rootDisk, UpperDir, "etc"), 0o755); err != nil {
		t.Fatalf("mkdir upper/etc: %v", err)
	}
	if err := os.Symlink("/etc/shadow", filepath.Join(rootDisk, UpperDir, "etc/hosts")); err != nil {
		t.Fatalf("plant malicious symlink: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDisk, UpperDir, "persisted.txt"), []byte("kept"), 0o644); err != nil {
		t.Fatalf("write persisted: %v", err)
	}

	const wantShm = int64(8 * 1024 * 1024)
	if err := AssembleRootfs(bundle, rootfs, HookOptions{
		RootDisk:    rootDisk,
		ImageRef:    "ubuntu:24.04",
		ImageDigest: "sha256:aaa",
		ShmBytes:    wantShm,
	}); err != nil {
		t.Fatalf("AssembleRootfs: %v", err)
	}

	// Verify base file, persisted file, moved /etc/hosts, and resized /dev/shm.
	if b, err := os.ReadFile(filepath.Join(rootfs, "etc/base.txt")); err != nil || string(b) != "from-base" {
		t.Fatalf("base file mismatch: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(rootfs, "persisted.txt")); err != nil || string(b) != "kept" {
		t.Fatalf("persisted file mismatch: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(rootfs, "etc/hosts")); err != nil || strings.TrimSpace(string(b)) != "127.0.0.1 app" {
		t.Fatalf("/etc/hosts mismatch: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(rootfs, "var/visible.txt")); err != nil || string(b) != "var" {
		t.Fatalf("shadowing /var mount not moved: %q err=%v", string(b), err)
	}
	var shmStat unix.Statfs_t
	if err := unix.Statfs(filepath.Join(rootfs, "dev/shm"), &shmStat); err != nil {
		t.Fatalf("statfs shm: %v", err)
	}
	gotShm := int64(shmStat.Blocks) * int64(shmStat.Bsize)
	if gotShm != wantShm {
		t.Fatalf("shm size = %d, want %d", gotShm, wantShm)
	}

	// Verify writes into rootfs land in upper/ using userxattr (opaque dir -> user.overlay.opaque=y).
	if err := os.WriteFile(filepath.Join(rootfs, "new-file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("write new file: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(rootDisk, UpperDir, "new-file.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("upper/new-file.txt mismatch: %q err=%v", string(b), err)
	}
	if err := os.RemoveAll(filepath.Join(rootfs, "etc/base.txt")); err != nil {
		t.Fatalf("remove base file: %v", err)
	}
	var whStat unix.Stat_t
	if err := unix.Lstat(filepath.Join(rootDisk, UpperDir, "etc/base.txt"), &whStat); err != nil {
		t.Fatalf("lstat whiteout: %v", err)
	}
	if whStat.Mode&unix.S_IFMT != unix.S_IFCHR || whStat.Rdev != 0 {
		t.Fatalf("expected 0:0 char whiteout, got mode=%#o rdev=%d", whStat.Mode, whStat.Rdev)
	}
}

func TestAdversarialSymlinkAndDeepResetDefense(t *testing.T) {
	requireRoot(t)

	t.Run("resizeShm rejects symlink escape out of rootfs", func(t *testing.T) {
		work := filepath.Join(t.TempDir(), "work")
		mountTmpfs(t, work)

		victim := filepath.Join(work, "victim-tmpfs")
		mountTmpfs(t, victim)

		rootfs := filepath.Join(work, "rootfs")
		if err := os.MkdirAll(filepath.Join(rootfs, "dev"), 0o755); err != nil {
			t.Fatalf("mkdir rootfs/dev: %v", err)
		}
		if err := os.Symlink(victim, filepath.Join(rootfs, "dev/shm")); err != nil {
			t.Fatalf("symlink dev/shm: %v", err)
		}

		if err := resizeShm(rootfs, 4*1024*1024); err == nil {
			t.Fatal("expected resizeShm to reject symlinked dev/shm")
		}
		var st unix.Statfs_t
		if err := unix.Statfs(victim, &st); err != nil {
			t.Fatalf("statfs victim: %v", err)
		}
		if int64(st.Blocks)*int64(st.Bsize) == 4*1024*1024 {
			t.Fatal("victim tmpfs outside rootfs was resized through symlink!")
		}
	})

	t.Run("RunOCIHook rejects symlinked config.json and relative root.path escape", func(t *testing.T) {
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "config.json"), []byte(`{"root":{"path":"rootfs"}}`), 0o644); err != nil {
			t.Fatalf("write outside config: %v", err)
		}
		bundle := t.TempDir()
		if err := os.Symlink(filepath.Join(outside, "config.json"), filepath.Join(bundle, "config.json")); err != nil {
			t.Fatalf("symlink config.json: %v", err)
		}
		if _, _, _, err := resolveBundleConfig(bundle); err == nil {
			t.Fatal("expected symlinked config.json to be rejected")
		}

		bundle2 := t.TempDir()
		if err := os.WriteFile(filepath.Join(bundle2, "config.json"), []byte(`{"root":{"path":"../../etc"}}`), 0o644); err != nil {
			t.Fatalf("write escaping config: %v", err)
		}
		if _, _, _, err := resolveBundleConfig(bundle2); err == nil {
			t.Fatal("expected relative root.path escape to be rejected")
		}
	})

	t.Run("reset handles deep directory tree without FD exhaustion", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err != nil {
			t.Fatalf("PrepareRootDisk: %v", err)
		}
		makeDeepTree(t, filepath.Join(root, UpperDir), 300)
		before := openFDCount(t)
		if _, err := prep(root, "ubuntu:24.04", "sha256:bbb", true); err != nil {
			t.Fatalf("PrepareRootDisk deep reset: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, UpperDir, "d")); !os.IsNotExist(err) {
			t.Fatalf("expected deep upper/d to be removed, err=%v", err)
		}
		if after := openFDCount(t); after != before {
			t.Fatalf("FD leak: %d open before, %d after", before, after)
		}
	})
}

// makeDeepTree builds depth nested "d" directories under dir, each holding two
// files, a 0000 subdirectory, and a symlink pointing outside.
func makeDeepTree(t *testing.T, dir string, depth int) {
	t.Helper()
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i := range depth {
		for _, f := range []string{"a", "b"} {
			ffd, err := unix.Openat(fd, f, unix.O_CREAT|unix.O_WRONLY|unix.O_CLOEXEC, 0o644)
			if err != nil {
				t.Fatalf("create level %d: %v", i, err)
			}
			_, _ = unix.Write(ffd, []byte("xy"))
			_ = unix.Close(ffd)
		}
		if err := unix.Mkdirat(fd, "locked", 0); err != nil {
			t.Fatal(err)
		}
		if err := unix.Symlinkat("/etc", fd, "sym"); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mkdirat(fd, "d", 0o755); err != nil {
			t.Fatal(err)
		}
		next, err := unix.Openat(fd, "d", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		_ = unix.Close(fd)
		if err != nil {
			t.Fatal(err)
		}
		fd = next
	}
	_ = unix.Close(fd)
}

func TestDirectoryEngine(t *testing.T) {
	requireRoot(t)

	t.Run("walkTreeAt visits every entry of deep and wide trees once", func(t *testing.T) {
		root := t.TempDir()
		mountTmpfs(t, root)
		const depth = 100
		makeDeepTree(t, root, depth)
		// A wide directory spanning many getdents64 batches.
		wide := filepath.Join(root, "wide")
		if err := os.Mkdir(wide, 0o755); err != nil {
			t.Fatal(err)
		}
		const width = 3000
		for i := range width {
			if err := os.WriteFile(filepath.Join(wide, fmt.Sprintf("file-with-a-longish-name-%05d", i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(rootFD) }()
		before := openFDCount(t)
		counts := map[uint8]int{}
		seen := map[string]int{}
		var entered int
		err = walkTreeAt(rootFD, func(_ int, name string, typ uint8) error {
			counts[typ]++
			seen[name]++
			return nil
		}, func(int) error { entered++; return nil })
		if err != nil {
			t.Fatalf("walkTreeAt: %v", err)
		}
		// Per level: a, b (reg), locked, d (dir), sym (lnk); plus wide/ and its files.
		if counts[unix.DT_REG] != 2*depth+width || counts[unix.DT_DIR] != 2*depth+1 || counts[unix.DT_LNK] != depth {
			t.Fatalf("walk counts = %v", counts)
		}
		if entered != 2*depth+1 {
			t.Fatalf("entered %d directories, want %d", entered, 2*depth+1)
		}
		if seen["file-with-a-longish-name-02999"] != 1 || seen["a"] != depth {
			t.Fatalf("unexpected visit multiplicity: %d %d", seen["file-with-a-longish-name-02999"], seen["a"])
		}
		if after := openFDCount(t); after != before {
			t.Fatalf("FD leak: %d before, %d after", before, after)
		}
	})

	t.Run("removeTreeAt honors the cleanup budget and resumes", func(t *testing.T) {
		root := t.TempDir()
		mountTmpfs(t, root)
		trash := filepath.Join(root, "trash")
		if err := os.Mkdir(trash, 0o755); err != nil {
			t.Fatal(err)
		}
		for i := range 2000 {
			if err := os.WriteFile(filepath.Join(trash, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		makeDeepTree(t, trash, 50)
		rootFD, err := unix.Open(root, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(rootFD) }()

		// An expired deadline stops early and leaves the remainder.
		if err := removeTreeAt(rootFD, "trash", time.Now().Add(-time.Second)); !errors.Is(err, errCleanupBudget) {
			t.Fatalf("expired budget: err = %v, want errCleanupBudget", err)
		}
		if _, err := os.Lstat(trash); err != nil {
			t.Fatalf("trash removed despite expired budget: %v", err)
		}
		// Unlimited budget finishes the job.
		if err := removeTreeAt(rootFD, "trash", time.Time{}); err != nil {
			t.Fatalf("removeTreeAt: %v", err)
		}
		if _, err := os.Lstat(trash); !os.IsNotExist(err) {
			t.Fatalf("trash still present: %v", err)
		}
		// Missing entries and plain files are handled.
		if err := removeTreeAt(rootFD, "missing", time.Time{}); err != nil {
			t.Fatalf("removeTreeAt missing: %v", err)
		}
		if err := os.WriteFile(filepath.Join(root, "plain"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc", filepath.Join(root, "link")); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"plain", "link"} {
			if err := removeTreeAt(rootFD, n, time.Time{}); err != nil {
				t.Fatalf("removeTreeAt %s: %v", n, err)
			}
		}
		if _, err := os.Stat("/etc/hostname"); err != nil && !os.IsNotExist(err) {
			t.Fatalf("symlink target affected: %v", err)
		}
	})

	t.Run("budget-limited reset leaves trash for later sweeps", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		if _, err := prep(root, "ubuntu:24.04", "sha256:aaa", false); err != nil {
			t.Fatal(err)
		}
		for i := range 3000 {
			if err := os.WriteFile(filepath.Join(root, UpperDir, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		meta, err := PrepareRootDisk(root, PrepareOptions{ImageRef: "ubuntu:24.04", ImageDigest: "sha256:bbb", Reset: true, CleanupBudget: time.Nanosecond})
		if err != nil {
			t.Fatalf("budgeted reset: %v", err)
		}
		if meta.RebaseCount != 1 {
			t.Fatalf("meta = %+v", meta)
		}
		rep, err := InspectRootDisk(root, "")
		if err != nil {
			t.Fatal(err)
		}
		if rep.ResetTrash == 0 || rep.UpperFiles != 0 {
			t.Fatalf("expected leftover trash and empty upper, got %+v", rep)
		}
		if _, err := prep(root, "ubuntu:24.04", "sha256:bbb", false); err != nil {
			t.Fatal(err)
		}
		if rep, _ := InspectRootDisk(root, ""); rep.ResetTrash != 0 {
			t.Fatalf("trash not swept by unlimited prepare: %+v", rep)
		}
	})

	t.Run("writeAtomicFileAt never follows a planted symlink", func(t *testing.T) {
		dir := t.TempDir()
		victim := filepath.Join(t.TempDir(), "victim")
		if err := os.WriteFile(victim, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, filepath.Join(dir, "f")); err != nil {
			t.Fatal(err)
		}
		dfd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = unix.Close(dfd) }()
		if err := writeAtomicFileAt(dfd, "f", []byte("new"), 0o600); err != nil {
			t.Fatalf("writeAtomicFileAt: %v", err)
		}
		if b, _ := os.ReadFile(victim); string(b) != "keep" {
			t.Fatal("wrote through symlink")
		}
		if b, err := readFileAt(dfd, "f", 16); err != nil || string(b) != "new" {
			t.Fatalf("readFileAt = %q %v", b, err)
		}
	})
}

func TestPrepareRootDiskResetGenerationAndMismatchPolicies(t *testing.T) {
	requireRoot(t)

	t.Run("reset-generation idempotent on match and resets on change", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		meta, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-1",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk initial: %v", err)
		}
		if meta.ResetGeneration != "gen-1" || meta.RebaseCount != 0 {
			t.Fatalf("unexpected initial meta: %+v", meta)
		}

		keepFile := filepath.Join(root, UpperDir, "keep.txt")
		if err := os.WriteFile(keepFile, []byte("persisted"), 0o644); err != nil {
			t.Fatalf("write keep file: %v", err)
		}

		// Same generation preserves upper/ and does not bump RebaseCount.
		meta, err = PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-1",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk matching gen: %v", err)
		}
		if meta.RebaseCount != 0 || meta.ResetGeneration != "gen-1" {
			t.Fatalf("unexpected meta after matching gen: %+v", meta)
		}
		if _, err := os.Stat(keepFile); err != nil {
			t.Fatalf("expected keep file to survive matching gen: %v", err)
		}

		// New generation triggers atomic reset and bumps RebaseCount.
		meta, err = PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-2",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk new gen: %v", err)
		}
		if meta.RebaseCount != 1 || meta.ResetGeneration != "gen-2" {
			t.Fatalf("unexpected meta after new gen: %+v", meta)
		}
		if _, err := os.Stat(keepFile); !os.IsNotExist(err) {
			t.Fatalf("expected keep file to be wiped on gen change, err=%v", err)
		}
	})

	t.Run("reset-generation resets non-empty work (e.g. volatile dirty) even when upper is empty", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		meta, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-1",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk initial: %v", err)
		}
		if meta.RebaseCount != 0 || meta.ResetGeneration != "gen-1" {
			t.Fatalf("unexpected initial meta: %+v", meta)
		}

		// Simulate Linux OverlayFS -o volatile leaving work/incompat/volatile/dirty
		// with an empty upper/.
		dirtyMarker := filepath.Join(root, WorkDir, "incompat", "volatile", "dirty")
		if err := os.MkdirAll(filepath.Dir(dirtyMarker), 0o700); err != nil {
			t.Fatalf("mkdir volatile incompat: %v", err)
		}
		if err := os.WriteFile(dirtyMarker, nil, 0o600); err != nil {
			t.Fatalf("write volatile dirty marker: %v", err)
		}

		// Advancing reset-generation must run resetAt and clean work/, not consume
		// the new generation token while leaving work/ dirty.
		meta, err = PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-2",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk gen-2: %v", err)
		}
		if meta.RebaseCount != 1 || meta.ResetGeneration != "gen-2" {
			t.Fatalf("unexpected meta after gen-2 reset: %+v", meta)
		}
		if _, err := os.Stat(dirtyMarker); !os.IsNotExist(err) {
			t.Fatalf("expected work/incompat/volatile/dirty to be cleared, stat err=%v", err)
		}
	})

	t.Run("reset-generation resets non-empty upper without existing meta", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		if err := os.MkdirAll(filepath.Join(root, UpperDir), 0o755); err != nil {
			t.Fatalf("mkdir upper: %v", err)
		}
		orphan := filepath.Join(root, UpperDir, "orphan.txt")
		if err := os.WriteFile(orphan, []byte("orphan"), 0o644); err != nil {
			t.Fatalf("write orphan: %v", err)
		}

		meta, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-init",
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk orphan reset: %v", err)
		}
		if meta.RebaseCount != 1 || meta.ResetGeneration != "gen-init" {
			t.Fatalf("unexpected meta: %+v", meta)
		}
		if _, err := os.Stat(orphan); !os.IsNotExist(err) {
			t.Fatalf("expected orphan file to be wiped, err=%v", err)
		}
	})

	t.Run("on-digest-mismatch fail allow and reset", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err != nil {
			t.Fatalf("PrepareRootDisk initial: %v", err)
		}

		dataFile := filepath.Join(root, UpperDir, "data.txt")
		if err := os.WriteFile(dataFile, []byte("state"), 0o644); err != nil {
			t.Fatalf("write data file: %v", err)
		}
		// Metadata without xattrNamespace (written by older releases) is accepted.
		oldMeta := `{"imageRef":"ubuntu:24.04","imageDigest":"sha256:aaa","resetGeneration":"gen-1"}`
		if err := os.WriteFile(filepath.Join(root, MetaDir, BaseImageFile), []byte(oldMeta), 0o600); err != nil {
			t.Fatalf("write meta: %v", err)
		}

		// Invalid policy rejected.
		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04",
			ImageDigest:      "sha256:bbb",
			OnDigestMismatch: "ignore",
		}); err == nil {
			t.Fatal("expected invalid OnDigestMismatch error")
		}

		// Explicit "fail" rejects mismatch and preserves data.
		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04",
			ImageDigest:      "sha256:bbb",
			OnDigestMismatch: DigestMismatchFail,
		}); err == nil {
			t.Fatal("expected fail on digest mismatch")
		}
		if _, err := os.Stat(dataFile); err != nil {
			t.Fatalf("expected data file preserved on fail: %v", err)
		}

		// "allow" preserves upper/ and updates meta.
		meta, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04-v2",
			ImageDigest:      "sha256:bbb",
			ResetGeneration:  "gen-1",
			OnDigestMismatch: DigestMismatchAllow,
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk allow: %v", err)
		}
		if meta.ImageRef != "ubuntu:24.04-v2" || meta.ImageDigest != "sha256:bbb" ||
			meta.RebaseCount != 1 || meta.ResetGeneration != "gen-1" ||
			meta.XattrNamespace != XattrNamespaceUser {
			t.Fatalf("unexpected allow meta: %+v", meta)
		}
		if b, err := os.ReadFile(dataFile); err != nil || string(b) != "state" {
			t.Fatalf("expected data file preserved on allow, got %q err=%v", string(b), err)
		}

		// "reset" wipes upper/, bumps RebaseCount, and pins new digest.
		meta, err = PrepareRootDisk(root, PrepareOptions{
			ImageRef:         "alpine:3.20",
			ImageDigest:      "sha256:ccc",
			ResetGeneration:  "gen-1",
			OnDigestMismatch: DigestMismatchReset,
		})
		if err != nil {
			t.Fatalf("PrepareRootDisk reset: %v", err)
		}
		if meta.ImageRef != "alpine:3.20" || meta.ImageDigest != "sha256:ccc" ||
			meta.RebaseCount != 2 || meta.ResetGeneration != "gen-1" {
			t.Fatalf("unexpected reset meta: %+v", meta)
		}
		if _, err := os.Stat(dataFile); !os.IsNotExist(err) {
			t.Fatalf("expected data file wiped on mismatch reset, err=%v", err)
		}
	})
}

func TestPrepareRootDiskCrashSafeSweepAndSubdirIsolation(t *testing.T) {
	requireRoot(t)

	t.Run("sweeps stale meta tmp and reset-trash entries", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err != nil {
			t.Fatalf("initial prepare: %v", err)
		}

		staleTmp := filepath.Join(root, MetaDir, ".base-image.json.99999.1.tmp")
		if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
			t.Fatalf("write stale tmp: %v", err)
		}
		staleTrashLocked := filepath.Join(root, ".reset-trash-upper.99999.1", "locked")
		if err := os.MkdirAll(staleTrashLocked, 0o755); err != nil {
			t.Fatalf("mkdir stale trash: %v", err)
		}
		if err := os.WriteFile(filepath.Join(staleTrashLocked, "old.txt"), []byte("old"), 0o644); err != nil {
			t.Fatalf("write stale trash file: %v", err)
		}
		if err := os.Chmod(staleTrashLocked, 0); err != nil {
			t.Fatalf("chmod stale trash locked: %v", err)
		}

		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err != nil {
			t.Fatalf("prepare sweep: %v", err)
		}
		if _, err := os.Stat(staleTmp); !os.IsNotExist(err) {
			t.Fatalf("expected stale meta tmp to be swept, err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(root, ".reset-trash-upper.99999.1")); !os.IsNotExist(err) {
			t.Fatalf("expected stale reset-trash to be swept, err=%v", err)
		}

		// Verify atomic reset cleans up its own .reset-trash-* entries.
		if err := os.WriteFile(filepath.Join(root, UpperDir, "live.txt"), []byte("live"), 0o644); err != nil {
			t.Fatalf("write live file: %v", err)
		}
		if _, err := PrepareRootDisk(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:bbb",
			Reset:       true,
		}); err != nil {
			t.Fatalf("atomic reset: %v", err)
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			t.Fatalf("readdir root: %v", err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), resetTrashPrefix) {
				t.Fatalf("unexpected leftover trash entry %q after reset", e.Name())
			}
		}
	})

	t.Run("subdir isolation and symlink escape rejection", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		outside := t.TempDir()

		if _, err := PrepareRootDisk(root, PrepareOptions{
			SubDir:      "team/app-a",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err != nil {
			t.Fatalf("prepare app-a: %v", err)
		}
		if _, err := PrepareRootDisk(root, PrepareOptions{
			SubDir:      "team/app-b",
			ImageRef:    "alpine:3.20",
			ImageDigest: "sha256:bbb",
		}); err != nil {
			t.Fatalf("prepare app-b: %v", err)
		}

		fileA := filepath.Join(root, "team/app-a", UpperDir, "a.txt")
		fileB := filepath.Join(root, "team/app-b", UpperDir, "b.txt")
		if err := os.WriteFile(fileA, []byte("a"), 0o644); err != nil {
			t.Fatalf("write fileA: %v", err)
		}
		if err := os.WriteFile(fileB, []byte("b"), 0o644); err != nil {
			t.Fatalf("write fileB: %v", err)
		}

		// Resetting app-a leaves app-b untouched.
		if _, err := PrepareRootDisk(root, PrepareOptions{
			SubDir:      "team/app-a",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa2",
			Reset:       true,
		}); err != nil {
			t.Fatalf("reset app-a: %v", err)
		}
		if _, err := os.Stat(fileA); !os.IsNotExist(err) {
			t.Fatalf("expected app-a file to be wiped, err=%v", err)
		}
		if b, err := os.ReadFile(fileB); err != nil || string(b) != "b" {
			t.Fatalf("expected app-b file preserved, got %q err=%v", string(b), err)
		}

		// Symlink subdir escape must be rejected by openat2(RESOLVE_BENEATH|RESOLVE_NO_SYMLINKS).
		if err := os.Symlink(outside, filepath.Join(root, "team/evil")); err != nil {
			t.Fatalf("symlink evil subdir: %v", err)
		}
		if _, err := PrepareRootDisk(root, PrepareOptions{
			SubDir:      "team/evil",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err == nil {
			t.Fatal("expected symlinked subdir to be rejected")
		}
	})
}

func TestPrepareRootDiskOwnerChownAndOCIMappings(t *testing.T) {
	t.Run("resolveBundleOwners parses uidMappings and gidMappings", func(t *testing.T) {
		bundle := t.TempDir()
		rootfs := filepath.Join(bundle, "rootfs")
		if err := os.MkdirAll(rootfs, 0o755); err != nil {
			t.Fatalf("mkdir rootfs: %v", err)
		}
		cfgJSON := `{
  "root": {"path": "rootfs"},
  "linux": {
    "uidMappings": [{"containerID": 0, "hostID": 100000, "size": 65536}],
    "gidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}]
  }
}`
		if err := os.WriteFile(filepath.Join(bundle, "config.json"), []byte(cfgJSON), 0o644); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		gotRootfs, uid, gid, err := resolveBundleConfig(bundle)
		if err != nil {
			t.Fatalf("resolveBundleConfig: %v", err)
		}
		if gotRootfs != rootfs || uid != 100000 || gid != 200000 {
			t.Fatalf("got (%q, %d, %d), want (%q, 100000, 200000)", gotRootfs, uid, gid, rootfs)
		}

		// Host ID 0, missing, empty, or non-root-start mappings leave owners unchanged (0).
		bundleHost := t.TempDir()
		if err := os.MkdirAll(filepath.Join(bundleHost, "rootfs"), 0o755); err != nil {
			t.Fatalf("mkdir rootfs: %v", err)
		}
		cfgHost := `{"root":{"path":"rootfs"},"linux":{"uidMappings":[{"containerID":0,"hostID":0,"size":1}]}}`
		if err := os.WriteFile(filepath.Join(bundleHost, "config.json"), []byte(cfgHost), 0o644); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		_, uid, gid, err = resolveBundleConfig(bundleHost)
		if err != nil {
			t.Fatalf("resolveBundleConfig host: %v", err)
		}
		if uid != 0 || gid != 0 {
			t.Fatalf("got (%d, %d), want (0, 0)", uid, gid)
		}

		for _, tc := range []struct {
			m    []ociIDMapping
			want int
		}{
			{[]ociIDMapping{{ContainerID: 0, HostID: 100000, Size: 0}}, 0},
			{[]ociIDMapping{{ContainerID: 1, HostID: 100000, Size: 65536}}, 0},
			{[]ociIDMapping{{ContainerID: 0, HostID: 1<<31 + 5, Size: 1}}, 0},
			{[]ociIDMapping{{ContainerID: 1, HostID: 5, Size: 10}, {ContainerID: 0, HostID: 300000, Size: 1}}, 300000},
		} {
			if got := resolveMappedOwner(tc.m); got != tc.want {
				t.Fatalf("resolveMappedOwner(%+v) = %d, want %d", tc.m, got, tc.want)
			}
		}
	})

	t.Run("one-sided mapping chowns only that side", func(t *testing.T) {
		requireRoot(t)
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		if _, err := PrepareRootDisk(root, PrepareOptions{SubDir: "u", OwnerUID: 123456}); err != nil {
			t.Fatal(err)
		}
		if _, err := PrepareRootDisk(root, PrepareOptions{SubDir: "g", OwnerGID: 654321}); err != nil {
			t.Fatal(err)
		}
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(root, "u", UpperDir), &st); err != nil || st.Uid != 123456 || st.Gid != 0 {
			t.Fatalf("uid-only owner = %d:%d (%v)", st.Uid, st.Gid, err)
		}
		if err := unix.Stat(filepath.Join(root, "g", UpperDir), &st); err != nil || st.Uid != 0 || st.Gid != 654321 {
			t.Fatalf("gid-only owner = %d:%d (%v)", st.Uid, st.Gid, err)
		}
	})

	t.Run("fchown upper on prepare and RunOCIHook with userns mappings", func(t *testing.T) {
		requireRoot(t)

		work := filepath.Join(t.TempDir(), "work")
		mountTmpfs(t, work)
		if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
			t.Fatalf("make work private: %v", err)
		}

		rootDisk := filepath.Join(work, "rootdisk")
		mountTmpfs(t, rootDisk)

		if _, err := PrepareRootDisk(rootDisk, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    100000,
			OwnerGID:    200000,
		}); err != nil {
			t.Fatalf("PrepareRootDisk chown: %v", err)
		}
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(rootDisk, UpperDir), &st); err != nil {
			t.Fatalf("stat upper: %v", err)
		}
		if st.Uid != 100000 || st.Gid != 200000 {
			t.Fatalf("upper owner = %d:%d, want 100000:200000", st.Uid, st.Gid)
		}

		// End-to-end RunOCIHook with config.json UID/GID mapping and SubDir.
		bundle := filepath.Join(work, "bundle")
		rootfs := filepath.Join(bundle, "rootfs")
		if err := os.MkdirAll(rootfs, 0o755); err != nil {
			t.Fatalf("mkdir rootfs: %v", err)
		}
		if err := os.WriteFile(filepath.Join(rootfs, "base.txt"), []byte("base"), 0o644); err != nil {
			t.Fatalf("write base: %v", err)
		}
		cfgJSON := `{
  "root": {"path": "rootfs"},
  "linux": {
    "uidMappings": [{"containerID": 0, "hostID": 100500, "size": 65536}],
    "gidMappings": [{"containerID": 0, "hostID": 100500, "size": 65536}]
  }
}`
		if err := os.WriteFile(filepath.Join(bundle, "config.json"), []byte(cfgJSON), 0o644); err != nil {
			t.Fatalf("write config.json: %v", err)
		}
		if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			t.Fatalf("bind mount rootfs: %v", err)
		}
		t.Cleanup(func() {
			_ = unix.Unmount(rootfs, unix.MNT_DETACH)
			_ = unix.Unmount(rootfs, unix.MNT_DETACH)
		})

		hookState := `{"bundle":"` + bundle + `"}`
		if err := RunOCIHook(strings.NewReader(hookState), HookOptions{
			RootDisk:    rootDisk,
			SubDir:      "ctr0",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
		}); err != nil {
			t.Fatalf("RunOCIHook: %v", err)
		}

		var subSt unix.Stat_t
		if err := unix.Stat(filepath.Join(rootDisk, "ctr0", UpperDir), &subSt); err != nil {
			t.Fatalf("stat ctr0/upper: %v", err)
		}
		if subSt.Uid != 100500 || subSt.Gid != 100500 {
			t.Fatalf("ctr0/upper owner = %d:%d, want 100500:100500", subSt.Uid, subSt.Gid)
		}
	})
}

func TestAssembleRootfsLowerDirsSubDirAndVolatile(t *testing.T) {
	requireRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfs(t, work)
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatalf("make work private: %v", err)
	}

	rootDisk := filepath.Join(work, "rootdisk")
	mountTmpfs(t, rootDisk)

	extra0 := filepath.Join(work, "extra0")
	extra1 := filepath.Join(work, "extra1")
	if err := os.MkdirAll(extra0, 0o755); err != nil {
		t.Fatalf("mkdir extra0: %v", err)
	}
	if err := os.MkdirAll(extra1, 0o755); err != nil {
		t.Fatalf("mkdir extra1: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra0, "extra0-only.txt"), []byte("e0"), 0o644); err != nil {
		t.Fatalf("write extra0-only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra0, "shared.txt"), []byte("from-extra0"), 0o644); err != nil {
		t.Fatalf("write extra0 shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra1, "extra1-only.txt"), []byte("e1"), 0o644); err != nil {
		t.Fatalf("write extra1-only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra1, "shared.txt"), []byte("from-extra1"), 0o644); err != nil {
		t.Fatalf("write extra1 shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(extra1, "e1-over-base.txt"), []byte("from-e1"), 0o644); err != nil {
		t.Fatalf("write e1-over-base: %v", err)
	}

	bundle := filepath.Join(work, "bundle")
	rootfs := filepath.Join(bundle, "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatalf("mkdir rootfs: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "base-only.txt"), []byte("base"), 0o644); err != nil {
		t.Fatalf("write base-only: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "shared.txt"), []byte("from-base"), 0o644); err != nil {
		t.Fatalf("write base shared: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootfs, "e1-over-base.txt"), []byte("from-base"), 0o644); err != nil {
		t.Fatalf("write base e1-over-base: %v", err)
	}

	// Reject unsafe LowerDirs before touching rootdisk.
	if err := AssembleRootfs(bundle, rootfs, HookOptions{
		RootDisk:    rootDisk,
		SubDir:      "svc/app",
		LowerDirs:   []string{"/etc"},
		ImageRef:    "ubuntu:24.04",
		ImageDigest: "sha256:aaa",
	}); err == nil {
		t.Fatal("expected unsafe LowerDirs /etc to be rejected")
	}

	// Duplicate lowerdirs (same inode via a bind mount) and the rootdisk itself
	// are rejected before the rootdisk is prepared, so no data can be reset.
	extra0Alias := filepath.Join(work, "extra0-alias")
	if err := os.MkdirAll(extra0Alias, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mount(extra0, extra0Alias, "", unix.MS_BIND, ""); err != nil {
		t.Fatalf("bind extra0 alias: %v", err)
	}
	t.Cleanup(func() { _ = unix.Unmount(extra0Alias, unix.MNT_DETACH) })
	for name, lowers := range map[string][]string{
		"duplicate":   {extra0, extra0Alias},
		"rootdisk":    {rootDisk},
		"subdir path": {filepath.Join(rootDisk, "svc")},
	} {
		err := AssembleRootfs(bundle, rootfs, HookOptions{
			RootDisk: rootDisk, SubDir: "svc", LowerDirs: lowers,
			ImageRef: "ubuntu:24.04", ImageDigest: "sha256:aaa", Reset: true,
		})
		if err == nil {
			t.Fatalf("%s lowerdirs accepted", name)
		}
	}
	if entries, _ := os.ReadDir(rootDisk); len(entries) != 0 {
		t.Fatalf("rootdisk touched by rejected assemblies: %v", entries)
	}

	if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		t.Fatalf("bind mount rootfs: %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Unmount(rootfs, unix.MNT_DETACH)
		_ = unix.Unmount(rootfs, unix.MNT_DETACH)
	})

	if err := AssembleRootfs(bundle, rootfs, HookOptions{
		RootDisk:    rootDisk,
		SubDir:      "svc/app",
		LowerDirs:   []string{extra0, extra1},
		ImageRef:    "ubuntu:24.04",
		ImageDigest: "sha256:aaa",
		Volatile:    true,
	}); err != nil {
		t.Fatalf("AssembleRootfs with LowerDirs+SubDir+Volatile: %v", err)
	}

	checks := map[string]string{
		"shared.txt":       "from-extra0",
		"e1-over-base.txt": "from-e1",
		"base-only.txt":    "base",
		"extra0-only.txt":  "e0",
		"extra1-only.txt":  "e1",
	}
	for name, want := range checks {
		b, err := os.ReadFile(filepath.Join(rootfs, name))
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q (err=%v), want %q", name, string(b), err, want)
		}
	}

	// Modifying a file from extra0 copies up into subdir upper/ and leaves extra0 intact.
	if err := os.WriteFile(filepath.Join(rootfs, "extra0-only.txt"), []byte("modified"), 0o644); err != nil {
		t.Fatalf("modify extra0-only in rootfs: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(rootDisk, "svc/app", UpperDir, "extra0-only.txt")); err != nil || string(b) != "modified" {
		t.Fatalf("subdir upper copy-up = %q err=%v, want modified", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(extra0, "extra0-only.txt")); err != nil || string(b) != "e0" {
		t.Fatalf("extra0 layer mutated! got %q err=%v", string(b), err)
	}

	// Verify volatile option is active in /proc/self/mountinfo.
	miData, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatalf("read /proc/self/mountinfo: %v", err)
	}
	var lastRootfsLine string
	for line := range strings.SplitSeq(string(miData), "\n") {
		if strings.Contains(line, " "+rootfs+" ") && strings.Contains(line, " - overlay ") {
			lastRootfsLine = line
		}
	}
	if !strings.Contains(lastRootfsLine, "volatile") {
		t.Fatalf("expected overlay mountinfo line to contain volatile, got %q", lastRootfsLine)
	}
}

func TestInspectRootDisk(t *testing.T) {
	requireRoot(t)

	t.Run("strictly read-only on uninitialized rootdisk", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		rep, err := InspectRootDisk(root, "")
		if err != nil {
			t.Fatalf("InspectRootDisk empty: %v", err)
		}
		if rep.MetaPresent || rep.UpperExists || rep.WorkExists || rep.Meta != nil {
			t.Fatalf("expected empty report, got %+v", rep)
		}
		if _, err := os.Stat(filepath.Join(root, MetaDir)); !os.IsNotExist(err) {
			t.Fatalf("InspectRootDisk must not create %s/, stat err=%v", MetaDir, err)
		}
		if _, err := InspectRootDisk(root, "missing/sub"); err == nil {
			t.Fatal("expected missing subdir error")
		}
		if _, err := os.Stat(filepath.Join(root, "missing")); !os.IsNotExist(err) {
			t.Fatalf("InspectRootDisk created subdir: %v", err)
		}
	})

	t.Run("counts files dirs whiteouts bytes and xattrs in subdir", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		if _, err := PrepareRootDisk(root, PrepareOptions{
			SubDir:          "workspace",
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "g1",
		}); err != nil {
			t.Fatalf("prepare subdir: %v", err)
		}

		upper := filepath.Join(root, "workspace", UpperDir)
		dir1 := filepath.Join(upper, "dir1")
		sub := filepath.Join(dir1, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir sub: %v", err)
		}
		if err := unix.Setxattr(dir1, "user.overlay.opaque", []byte("y"), 0); err != nil {
			t.Fatalf("set user opaque: %v", err)
		}
		if err := unix.Setxattr(sub, "user.overlay.redirect", []byte("/x"), 0); err != nil {
			t.Fatalf("set user redirect: %v", err)
		}
		// Unrelated user xattrs are not counted.
		if err := unix.Setxattr(sub, "user.other", []byte("1"), 0); err != nil {
			t.Fatalf("set user.other: %v", err)
		}
		// A zero-byte xattr whiteout file.
		xwh := filepath.Join(dir1, "xwh")
		if err := os.WriteFile(xwh, nil, 0o000); err != nil {
			t.Fatal(err)
		}
		if err := unix.Setxattr(xwh, "user.overlay.whiteout", nil, 0); err != nil {
			t.Fatalf("set user whiteout: %v", err)
		}
		if err := os.MkdirAll(filepath.Join(root, "workspace", ".reset-trash-1.1.upper"), 0o700); err != nil {
			t.Fatal(err)
		}
		f1 := filepath.Join(dir1, "file1.bin")
		if err := os.WriteFile(f1, []byte("hello"), 0o644); err != nil {
			t.Fatalf("write file1: %v", err)
		}
		// Xattrs on non-empty regular files are irrelevant to OverlayFS and skipped.
		if err := unix.Setxattr(f1, "user.overlay.redirect", []byte("orig"), 0); err != nil {
			t.Fatalf("set user redirect: %v", err)
		}
		if err := os.WriteFile(filepath.Join(sub, "file2.bin"), []byte("0123456789"), 0o644); err != nil {
			t.Fatalf("write file2: %v", err)
		}
		if err := unix.Mknod(filepath.Join(dir1, "wh"), unix.S_IFCHR|0o600, 0); err != nil {
			t.Fatalf("mknod whiteout: %v", err)
		}
		if err := os.Symlink("/etc/passwd", filepath.Join(dir1, "sym")); err != nil {
			t.Fatalf("symlink inside upper: %v", err)
		}

		rep, err := InspectRootDisk(root, "workspace")
		if err != nil {
			t.Fatalf("InspectRootDisk subdir: %v", err)
		}
		if !rep.MetaPresent || rep.Meta == nil || rep.Meta.ImageDigest != "sha256:aaa" || rep.Meta.ResetGeneration != "g1" {
			t.Fatalf("unexpected meta in report: %+v", rep)
		}
		if !rep.UpperExists || !rep.WorkExists ||
			rep.UpperDirs != 2 || rep.UpperFiles != 3 || rep.UpperWhiteouts != 2 ||
			rep.UpperBytes != 15 || rep.UserOverlayXattrs != 3 || rep.ResetTrash != 1 {
			t.Fatalf("unexpected inspect counts: %+v", rep)
		}
	})

	t.Run("rejects symlinked upper and symlinked subdir", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		outside := t.TempDir()

		if err := os.Symlink(outside, filepath.Join(root, UpperDir)); err != nil {
			t.Fatalf("symlink upper: %v", err)
		}
		if _, err := InspectRootDisk(root, ""); err == nil {
			t.Fatal("expected InspectRootDisk to reject symlinked upper/")
		}
		if err := os.Symlink(outside, filepath.Join(root, "evil-sub")); err != nil {
			t.Fatalf("symlink subdir: %v", err)
		}
		if _, err := InspectRootDisk(root, "evil-sub"); err == nil {
			t.Fatal("expected InspectRootDisk to reject symlinked subdir")
		}
	})
}

func TestRunPreflight(t *testing.T) {
	d := t.TempDir()
	sockPath := filepath.Join(d, "nri.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer func() { _ = ln.Close() }()

	hookPath := filepath.Join(d, "overlay-nri")
	if err := os.WriteFile(hookPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatalf("write hook binary: %v", err)
	}

	rep := RunPreflight(sockPath, hookPath)
	if rep.Kernel == "" {
		t.Fatal("expected non-empty Kernel in PreflightReport")
	}
	var seenSocket, seenHook, seenKernel, seenOpenat2, seenOverlay, seenUserxattr bool
	for _, c := range rep.Checks {
		switch c.Name {
		case "kernel":
			seenKernel = true
		case "openat2":
			seenOpenat2 = true
		case "overlayfs":
			seenOverlay = true
		case "userxattr":
			seenUserxattr = true
		case "nri_socket":
			seenSocket = true
			if c.Status != "ok" {
				t.Fatalf("expected nri_socket ok, got %+v", c)
			}
		case "hook_binary":
			seenHook = true
			if c.Status != "ok" {
				t.Fatalf("expected hook_binary ok, got %+v", c)
			}
		}
	}
	if !seenKernel || !seenOpenat2 || !seenOverlay || !seenUserxattr || !seenSocket || !seenHook {
		t.Fatalf("missing expected preflight checks: %+v", rep.Checks)
	}

	// Missing socket fails.
	badSock := RunPreflight(filepath.Join(d, "missing.sock"), hookPath)
	if badSock.OK {
		t.Fatalf("expected OK=false when socket is missing: %+v", badSock)
	}

	// Non-socket file fails.
	notSock := filepath.Join(d, "not-a-sock")
	if err := os.WriteFile(notSock, []byte("x"), 0o600); err != nil {
		t.Fatalf("write file: %v", err)
	}
	if r := RunPreflight(notSock, ""); r.OK {
		t.Fatalf("expected OK=false for non-socket path: %+v", r)
	}

	// Non-executable hook binary fails.
	nonExecHook := filepath.Join(d, "non-exec")
	if err := os.WriteFile(nonExecHook, []byte("x"), 0o644); err != nil {
		t.Fatalf("write non-exec hook: %v", err)
	}
	if r := RunPreflight("", nonExecHook); r.OK {
		t.Fatalf("expected OK=false for non-executable hook: %+v", r)
	}

	// Missing hook binary with writable parent reports warn (not fail).
	missingHookRep := RunPreflight("", filepath.Join(d, "future-hook"))
	for _, c := range missingHookRep.Checks {
		if c.Name == "hook_binary" && c.Status != "warn" {
			t.Fatalf("expected hook_binary warn for writable parent, got %+v", c)
		}
	}

	// Hook binary under non-directory file parent fails.
	if r := RunPreflight("", filepath.Join(notSock, "hook")); r.OK {
		t.Fatalf("expected OK=false when hook parent is a regular file: %+v", r)
	}
}

func TestValidateRootDiskDeviceAdminSymlinkAndMountpoint(t *testing.T) {
	requireRoot(t)

	base := t.TempDir()
	realKubelet := filepath.Join(base, "data", "kubelet")
	mountPoint := filepath.Join(realKubelet, "pods", "uid-1", "volumes", "kubernetes.io~csi", "pvc-1", "mount")
	mountTmpfs(t, mountPoint)

	// Intermediate symlink (/var/lib/kubelet -> /data/kubelet pattern) must succeed.
	symlinkKubelet := filepath.Join(base, "kubelet-link")
	if err := os.Symlink(realKubelet, symlinkKubelet); err != nil {
		t.Fatalf("symlink kubelet dir: %v", err)
	}
	viaAdminSymlink := filepath.Join(symlinkKubelet, "pods", "uid-1", "volumes", "kubernetes.io~csi", "pvc-1", "mount")
	if err := validateRootDiskDevice(viaAdminSymlink, false); err != nil {
		t.Fatalf("validateRootDiskDevice rejected intermediate admin symlink: %v", err)
	}

	// Final-component symlink must be rejected.
	finalSymlink := filepath.Join(base, "final-link")
	if err := os.Symlink(mountPoint, finalSymlink); err != nil {
		t.Fatalf("symlink final rootdisk: %v", err)
	}
	if err := validateRootDiskDevice(finalSymlink, false); err == nil {
		t.Fatal("expected final-component symlink rootdisk to be rejected")
	}

	// Plain non-mountpoint subdirectory inside a separate mounted filesystem
	// (simulating emptyDir on a dedicated /var/lib/kubelet partition) must be
	// rejected when allowEmptyDir is false (on STATX_ATTR_MOUNT_ROOT kernels)
	// and accepted when allowEmptyDir is true.
	plainSubdir := filepath.Join(mountPoint, "plain-emptydir")
	if err := os.MkdirAll(plainSubdir, 0o755); err != nil {
		t.Fatalf("mkdir plainSubdir: %v", err)
	}
	fd, err := unix.Open(plainSubdir, unix.O_PATH|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatalf("open plainSubdir: %v", err)
	}
	_, statxSupported, statxErr := isFDMountRoot(fd)
	_ = unix.Close(fd)
	if statxErr != nil {
		t.Fatalf("isFDMountRoot: %v", statxErr)
	}
	if statxSupported {
		if err := validateRootDiskDevice(plainSubdir, false); err == nil {
			t.Fatal("expected non-mountpoint subdirectory on separate filesystem to be rejected when allowEmptyDir=false")
		}
	}
	if err := validateRootDiskDevice(plainSubdir, true); err != nil {
		t.Fatalf("validateRootDiskDevice with allowEmptyDir=true rejected plainSubdir: %v", err)
	}

	// Also verify probeSupportsUserXattr cleans up its temporary attribute.
	if supported, err := probeSupportsUserXattr(mountPoint); err != nil {
		t.Fatalf("probeSupportsUserXattr: %v", err)
	} else if supported {
		var buf [8]byte
		if _, xerr := unix.Getxattr(mountPoint, "user.overlay_probe", buf[:]); !errors.Is(xerr, unix.ENODATA) {
			t.Fatalf("expected user.overlay_probe to be removed, getxattr err=%v", xerr)
		}
	}
}

func TestClassifyOverlayMountErrorAndSubDirValidation(t *testing.T) {
	if got := classifyOverlayMountError(nil, false); got != nil {
		t.Fatalf("expected nil for nil err, got %v", got)
	}
	errPlain := classifyOverlayMountError(unix.EINVAL, false)
	if !errors.Is(errPlain, unix.EINVAL) || !strings.Contains(errPlain.Error(), "5.11") || !strings.Contains(errPlain.Error(), "work/incompat/volatile/dirty") {
		t.Fatalf("unexpected EINVAL classification: %v", errPlain)
	}
	errUserNS := classifyOverlayMountError(unix.EOPNOTSUPP, true)
	if !errors.Is(errUserNS, unix.EOPNOTSUPP) || !strings.Contains(errUserNS.Error(), "6.3") {
		t.Fatalf("unexpected EOPNOTSUPP userNS classification: %v", errUserNS)
	}
	if err := classifyOverlayMountError(unix.ENOSPC, false); !errors.Is(err, unix.ENOSPC) {
		t.Fatalf("unexpected ENOSPC classification: %v", err)
	}
	if err := classifyOverlayMountError(unix.EROFS, false); !errors.Is(err, unix.EROFS) {
		t.Fatalf("unexpected EROFS classification: %v", err)
	}

	for _, valid := range []string{"app", "team/app", "a/b/c-1_2"} {
		if err := ValidateSubDir(valid); err != nil {
			t.Fatalf("ValidateSubDir(%q) rejected valid subdir: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", "   ", " app", "app ", "/abs", "trail/", ".", "..",
		"a/../b", "a/./b", "a//b", "a,b", `a\b`, "a:b", "a\nb", "a\x00b",
		strings.Repeat("a", 257),
	} {
		if err := ValidateSubDir(invalid); err == nil {
			t.Fatalf("ValidateSubDir(%q) accepted invalid subdir", invalid)
		}
	}

	if maj, min, ok := parseKernelMajorMinor("6.8.0-45-generic"); !ok || maj != 6 || min != 8 {
		t.Fatalf("parseKernelMajorMinor failed: %d.%d ok=%v", maj, min, ok)
	}
	if maj, min, ok := parseKernelMajorMinor("5.11"); !ok || maj != 5 || min != 11 {
		t.Fatalf("parseKernelMajorMinor failed: %d.%d ok=%v", maj, min, ok)
	}
	if _, _, ok := parseKernelMajorMinor("invalid"); ok {
		t.Fatal("expected parseKernelMajorMinor to reject invalid input")
	}
}
