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
	"os"
	"path/filepath"
	"strings"
	"testing"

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

func TestPrepareRootDiskPinResetAndXattrMigration(t *testing.T) {
	requireRoot(t)

	root := filepath.Join(t.TempDir(), "rootdisk")
	mountTmpfs(t, root)

	// 1. Fresh root disk pins the image digest and sets XattrNamespaceUser.
	meta, err := PrepareRootDisk(root, "ubuntu:24.04", "sha256:aaa", false)
	if err != nil {
		t.Fatalf("PrepareRootDisk fresh: %v", err)
	}
	if meta.ImageDigest != "sha256:aaa" || meta.XattrNamespace != XattrNamespaceUser {
		t.Fatalf("unexpected fresh meta: %+v", meta)
	}

	// 2. Write a file in upper/ and a directory with legacy trusted.overlay.opaque.
	opaqueDir := filepath.Join(root, UpperDir, "replaced")
	if err := os.MkdirAll(opaqueDir, 0o755); err != nil {
		t.Fatalf("mkdir opaque: %v", err)
	}
	if err := unix.Setxattr(opaqueDir, xattrTrustedOpaque, []byte("y"), 0); err != nil {
		t.Fatalf("set trusted.overlay.opaque: %v", err)
	}
	// Simulate pre-userxattr metadata (no XattrNamespace field) and stale legacy files.
	legacyMeta := `{"imageRef":"ubuntu:24.04","imageDigest":"sha256:aaa"}`
	if err := os.WriteFile(filepath.Join(root, MetaDir, BaseImageFile), []byte(legacyMeta), 0o600); err != nil {
		t.Fatalf("write legacy meta: %v", err)
	}
	legacyOpaque := filepath.Join(root, MetaDir, legacyOpaqueFile)
	if err := os.WriteFile(legacyOpaque, []byte(`["replaced"]`), 0o600); err != nil {
		t.Fatalf("write legacy opaque: %v", err)
	}

	// 3. Mismatched digest must be refused when upper/ is non-empty.
	if _, err := PrepareRootDisk(root, "ubuntu:24.04", "sha256:bbb", false); err == nil {
		t.Fatalf("expected digest mismatch error")
	}

	// 4. Matching digest triggers one-time xattr migration from trusted -> user.
	meta, err = PrepareRootDisk(root, "ubuntu:24.04", "sha256:aaa", false)
	if err != nil {
		t.Fatalf("PrepareRootDisk migrate: %v", err)
	}
	if meta.XattrNamespace != XattrNamespaceUser {
		t.Fatalf("expected XattrNamespace=%q, got %+v", XattrNamespaceUser, meta)
	}
	buf := make([]byte, 16)
	n, err := unix.Getxattr(opaqueDir, xattrUserOpaque, buf)
	if err != nil || string(buf[:n]) != "y" {
		t.Fatalf("expected user.overlay.opaque=y, got %q err=%v", string(buf[:n]), err)
	}
	if _, err := unix.Getxattr(opaqueDir, xattrTrustedOpaque, buf); err == nil {
		t.Fatalf("expected trusted.overlay.opaque to be removed after migration")
	}
	if _, err := os.Stat(legacyOpaque); !os.IsNotExist(err) {
		t.Fatalf("expected legacy opaque-dirs.json to be removed after migration, err=%v", err)
	}

	// Create a 0000 mode directory in upper/ to ensure reset handles restricted dirs.
	lockedDir := filepath.Join(root, UpperDir, "locked")
	if err := os.MkdirAll(filepath.Join(lockedDir, "sub"), 0o755); err != nil {
		t.Fatalf("mkdir locked: %v", err)
	}
	if err := os.Chmod(lockedDir, 0); err != nil {
		t.Fatalf("chmod 0000: %v", err)
	}

	// 5. Reset wipes upper/ and bumps RebaseCount, allowing a new base digest.
	meta, err = PrepareRootDisk(root, "ubuntu:24.04", "sha256:bbb", true)
	if err != nil {
		t.Fatalf("PrepareRootDisk reset: %v", err)
	}
	if meta.RebaseCount != 1 || meta.ImageDigest != "sha256:bbb" {
		t.Fatalf("unexpected reset meta: %+v", meta)
	}
	if _, err := os.Stat(opaqueDir); !os.IsNotExist(err) {
		t.Fatalf("expected upper/ to be wiped on reset, stat err=%v", err)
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
	if _, err := PrepareRootDisk(root, "ubuntu:24.04", "sha256:aaa", false); err == nil {
		t.Fatalf("expected symlink upper/ to be rejected by RESOLVE_NO_SYMLINKS")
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

	hostHosts := filepath.Join(work, "host-hosts")
	if err := os.WriteFile(hostHosts, []byte("127.0.0.1 devbox\n"), 0o644); err != nil {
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
	if _, err := PrepareRootDisk(rootDisk, "ubuntu:24.04", "sha256:aaa", false); err != nil {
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
	if b, err := os.ReadFile(filepath.Join(rootfs, "etc/hosts")); err != nil || strings.TrimSpace(string(b)) != "127.0.0.1 devbox" {
		t.Fatalf("/etc/hosts mismatch: %q err=%v", string(b), err)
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
		if _, err := resolveBundleRootfs(bundle); err == nil {
			t.Fatal("expected symlinked config.json to be rejected")
		}

		bundle2 := t.TempDir()
		if err := os.WriteFile(filepath.Join(bundle2, "config.json"), []byte(`{"root":{"path":"../../etc"}}`), 0o644); err != nil {
			t.Fatalf("write escaping config: %v", err)
		}
		if _, err := resolveBundleRootfs(bundle2); err == nil {
			t.Fatal("expected relative root.path escape to be rejected")
		}
	})

	t.Run("reset handles deep directory tree without FD exhaustion", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)
		if _, err := PrepareRootDisk(root, "ubuntu:24.04", "sha256:aaa", false); err != nil {
			t.Fatalf("PrepareRootDisk: %v", err)
		}
		cur := filepath.Join(root, UpperDir)
		for range 80 {
			cur = filepath.Join(cur, "d")
		}
		if err := os.MkdirAll(cur, 0o755); err != nil {
			t.Fatalf("mkdir deep tree: %v", err)
		}
		if err := os.WriteFile(filepath.Join(cur, "leaf.txt"), []byte("x"), 0o644); err != nil {
			t.Fatalf("write leaf: %v", err)
		}
		if _, err := PrepareRootDisk(root, "ubuntu:24.04", "sha256:bbb", true); err != nil {
			t.Fatalf("PrepareRootDisk deep reset: %v", err)
		}
		if _, err := os.Stat(filepath.Join(root, UpperDir, "d")); !os.IsNotExist(err) {
			t.Fatalf("expected deep upper/d to be removed, err=%v", err)
		}
	})
}
