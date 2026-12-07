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
	"net"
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

func TestPrepareRootDiskResetGenerationAndMismatchPolicies(t *testing.T) {
	requireRoot(t)

	t.Run("reset-generation idempotent on match and resets on change", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		meta, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-1",
			OwnerUID:        -1,
			OwnerGID:        -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions initial: %v", err)
		}
		if meta.ResetGeneration != "gen-1" || meta.RebaseCount != 0 {
			t.Fatalf("unexpected initial meta: %+v", meta)
		}

		keepFile := filepath.Join(root, UpperDir, "keep.txt")
		if err := os.WriteFile(keepFile, []byte("persisted"), 0o644); err != nil {
			t.Fatalf("write keep file: %v", err)
		}

		// Same generation preserves upper/ and does not bump RebaseCount.
		meta, err = PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-1",
			OwnerUID:        -1,
			OwnerGID:        -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions matching gen: %v", err)
		}
		if meta.RebaseCount != 0 || meta.ResetGeneration != "gen-1" {
			t.Fatalf("unexpected meta after matching gen: %+v", meta)
		}
		if _, err := os.Stat(keepFile); err != nil {
			t.Fatalf("expected keep file to survive matching gen: %v", err)
		}

		// New generation triggers atomic reset and bumps RebaseCount.
		meta, err = PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-2",
			OwnerUID:        -1,
			OwnerGID:        -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions new gen: %v", err)
		}
		if meta.RebaseCount != 1 || meta.ResetGeneration != "gen-2" {
			t.Fatalf("unexpected meta after new gen: %+v", meta)
		}
		if _, err := os.Stat(keepFile); !os.IsNotExist(err) {
			t.Fatalf("expected keep file to be wiped on gen change, err=%v", err)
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

		meta, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "gen-init",
			OwnerUID:        -1,
			OwnerGID:        -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions orphan reset: %v", err)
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

		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    -1,
			OwnerGID:    -1,
		}); err != nil {
			t.Fatalf("PrepareRootDiskWithOptions initial: %v", err)
		}

		dataFile := filepath.Join(root, UpperDir, "data.txt")
		if err := os.WriteFile(dataFile, []byte("state"), 0o644); err != nil {
			t.Fatalf("write data file: %v", err)
		}
		opaqueDir := filepath.Join(root, UpperDir, "opaque")
		if err := os.MkdirAll(opaqueDir, 0o755); err != nil {
			t.Fatalf("mkdir opaque: %v", err)
		}
		if err := unix.Setxattr(opaqueDir, xattrTrustedOpaque, []byte("y"), 0); err != nil {
			t.Fatalf("set trusted xattr: %v", err)
		}
		// Simulate pre-userxattr metadata so "allow" exercises migration too.
		legacyMeta := `{"imageRef":"ubuntu:24.04","imageDigest":"sha256:aaa","resetGeneration":"gen-1"}`
		if err := os.WriteFile(filepath.Join(root, MetaDir, BaseImageFile), []byte(legacyMeta), 0o600); err != nil {
			t.Fatalf("write legacy meta: %v", err)
		}

		// Invalid policy rejected.
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04",
			ImageDigest:      "sha256:bbb",
			OnDigestMismatch: "ignore",
			OwnerUID:         -1,
			OwnerGID:         -1,
		}); err == nil {
			t.Fatal("expected invalid OnDigestMismatch error")
		}

		// Explicit "fail" rejects mismatch and preserves data.
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04",
			ImageDigest:      "sha256:bbb",
			OnDigestMismatch: DigestMismatchFail,
			OwnerUID:         -1,
			OwnerGID:         -1,
		}); err == nil {
			t.Fatal("expected fail on digest mismatch")
		}
		if _, err := os.Stat(dataFile); err != nil {
			t.Fatalf("expected data file preserved on fail: %v", err)
		}

		// "allow" preserves upper/, migrates trusted->user xattrs, and updates meta.
		meta, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:         "ubuntu:24.04-v2",
			ImageDigest:      "sha256:bbb",
			ResetGeneration:  "gen-1",
			OnDigestMismatch: DigestMismatchAllow,
			OwnerUID:         -1,
			OwnerGID:         -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions allow: %v", err)
		}
		if meta.ImageRef != "ubuntu:24.04-v2" || meta.ImageDigest != "sha256:bbb" ||
			meta.RebaseCount != 1 || meta.ResetGeneration != "gen-1" ||
			meta.XattrNamespace != XattrNamespaceUser {
			t.Fatalf("unexpected allow meta: %+v", meta)
		}
		if b, err := os.ReadFile(dataFile); err != nil || string(b) != "state" {
			t.Fatalf("expected data file preserved on allow, got %q err=%v", string(b), err)
		}
		buf := make([]byte, 16)
		if n, err := unix.Getxattr(opaqueDir, xattrUserOpaque, buf); err != nil || string(buf[:n]) != "y" {
			t.Fatalf("expected migrated user.overlay.opaque=y, got %q err=%v", string(buf[:n]), err)
		}

		// "reset" wipes upper/, bumps RebaseCount, and pins new digest.
		meta, err = PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:         "alpine:3.20",
			ImageDigest:      "sha256:ccc",
			ResetGeneration:  "gen-1",
			OnDigestMismatch: DigestMismatchReset,
			OwnerUID:         -1,
			OwnerGID:         -1,
		})
		if err != nil {
			t.Fatalf("PrepareRootDiskWithOptions reset: %v", err)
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

		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    -1,
			OwnerGID:    -1,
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

		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    -1,
			OwnerGID:    -1,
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
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:bbb",
			Reset:       true,
			OwnerUID:    -1,
			OwnerGID:    -1,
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

		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			SubDir:      "team/app-a",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    -1,
			OwnerGID:    -1,
		}); err != nil {
			t.Fatalf("prepare app-a: %v", err)
		}
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			SubDir:      "team/app-b",
			ImageRef:    "alpine:3.20",
			ImageDigest: "sha256:bbb",
			OwnerUID:    -1,
			OwnerGID:    -1,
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
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			SubDir:      "team/app-a",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa2",
			Reset:       true,
			OwnerUID:    -1,
			OwnerGID:    -1,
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
		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			SubDir:      "team/evil",
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    -1,
			OwnerGID:    -1,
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

		// Host ID 0 or missing mappings return -1, -1.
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
		if uid != -1 || gid != -1 {
			t.Fatalf("got (%d, %d), want (-1, -1)", uid, gid)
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

		if _, err := PrepareRootDiskWithOptions(rootDisk, PrepareOptions{
			ImageRef:    "ubuntu:24.04",
			ImageDigest: "sha256:aaa",
			OwnerUID:    100000,
			OwnerGID:    200000,
		}); err != nil {
			t.Fatalf("PrepareRootDiskWithOptions chown: %v", err)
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
	})

	t.Run("counts files dirs whiteouts bytes and xattrs in subdir", func(t *testing.T) {
		root := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfs(t, root)

		if _, err := PrepareRootDiskWithOptions(root, PrepareOptions{
			SubDir:          "devbox",
			ImageRef:        "ubuntu:24.04",
			ImageDigest:     "sha256:aaa",
			ResetGeneration: "g1",
			OwnerUID:        -1,
			OwnerGID:        -1,
		}); err != nil {
			t.Fatalf("prepare subdir: %v", err)
		}

		upper := filepath.Join(root, "devbox", UpperDir)
		dir1 := filepath.Join(upper, "dir1")
		sub := filepath.Join(dir1, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatalf("mkdir sub: %v", err)
		}
		if err := unix.Setxattr(dir1, xattrUserOpaque, []byte("y"), 0); err != nil {
			t.Fatalf("set user opaque: %v", err)
		}
		if err := unix.Setxattr(sub, xattrTrustedOpaque, []byte("y"), 0); err != nil {
			t.Fatalf("set trusted opaque: %v", err)
		}
		f1 := filepath.Join(dir1, "file1.bin")
		if err := os.WriteFile(f1, []byte("hello"), 0o644); err != nil {
			t.Fatalf("write file1: %v", err)
		}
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

		rep, err := InspectRootDisk(root, "devbox")
		if err != nil {
			t.Fatalf("InspectRootDisk subdir: %v", err)
		}
		if !rep.MetaPresent || rep.Meta == nil || rep.Meta.ImageDigest != "sha256:aaa" || rep.Meta.ResetGeneration != "g1" {
			t.Fatalf("unexpected meta in report: %+v", rep)
		}
		if !rep.UpperExists || !rep.WorkExists ||
			rep.UpperDirs != 2 || rep.UpperFiles != 2 || rep.UpperWhiteouts != 1 ||
			rep.UpperBytes != 15 || rep.UserOverlayXattrs != 2 || rep.TrustedOverlayXattrs != 1 {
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

func TestClassifyOverlayMountErrorAndSubDirValidation(t *testing.T) {
	if got := classifyOverlayMountError(nil, false); got != nil {
		t.Fatalf("expected nil for nil err, got %v", got)
	}
	errPlain := classifyOverlayMountError(unix.EINVAL, false)
	if !errors.Is(errPlain, unix.EINVAL) || !strings.Contains(errPlain.Error(), "5.11") {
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
		if err := validateSubDirPath(valid); err != nil {
			t.Fatalf("validateSubDirPath(%q) rejected valid subdir: %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", "   ", " app", "app ", "/abs", "trail/", ".", "..",
		"a/../b", "a/./b", "a//b", "a,b", `a\b`, "a:b", "a\nb", "a\x00b",
		strings.Repeat("a", 257),
	} {
		if err := validateSubDirPath(invalid); err == nil {
			t.Fatalf("validateSubDirPath(%q) accepted invalid subdir", invalid)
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
