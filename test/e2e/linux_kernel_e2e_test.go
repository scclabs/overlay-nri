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

package e2e_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
	"golang.org/x/sys/unix"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

const (
	mountNSHelperEnv = "OVERLAY_NRI_E2E_MOUNTNS_HELPER"
	holdLockDirEnv   = "OVERLAY_NRI_E2E_HOLD_LOCK_DIR"
)

func init() {
	mountNSHelperMain = func() (bool, int) {
		if lockDir := os.Getenv(holdLockDirEnv); lockDir != "" {
			fd, err := unix.Open(lockDir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
			if err != nil {
				fmt.Fprintf(os.Stderr, "open lock dir: %v\n", err)
				return true, 2
			}
			if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
				fmt.Fprintf(os.Stderr, "flock: %v\n", err)
				return true, 2
			}
			_, _ = os.Stdout.WriteString("LOCKED\n")
			select {}
		}
		if os.Getenv(mountNSHelperEnv) != "1" {
			return false, 0
		}
		return true, runMountNSHelper()
	}
}

type helperMount struct {
	Destination string   `json:"destination"`
	Source      string   `json:"source"`
	Type        string   `json:"type"`
	Options     []string `json:"options,omitempty"`
	IsFile      bool     `json:"isFile,omitempty"`
}

type mountNSHelperSpec struct {
	BundleDir           string            `json:"bundleDir"`
	RootfsPath          string            `json:"rootfsPath"`
	HookPath            string            `json:"hookPath"`
	HookArgs            []string          `json:"hookArgs"`
	HookEnv             []string          `json:"hookEnv"`
	HookStdin           string            `json:"hookStdin,omitempty"` // defaults to {"bundle": BundleDir}
	SkipSlaveRoot       bool              `json:"skipSlaveRoot,omitempty"`
	SkipBindRootfs      bool              `json:"skipBindRootfs,omitempty"`
	InitialShmSize      string            `json:"initialShmSize,omitempty"`
	SetupShadowedVar    bool              `json:"setupShadowedVar,omitempty"`
	ExtraMounts         []helperMount     `json:"extraMounts,omitempty"`
	ReadFiles           []string          `json:"readFiles,omitempty"`
	WriteFiles          map[string]string `json:"writeFiles,omitempty"`
	RemoveFiles         []string          `json:"removeFiles,omitempty"`
	StatFSPaths         []string          `json:"statfsPaths,omitempty"`
	CheckMountInfo      bool              `json:"checkMountInfo,omitempty"`
}

type statFSInfo struct {
	Type  int64 `json:"type"`
	Bytes int64 `json:"bytes"`
}

type mountNSHelperResult struct {
	SetupErr      string                `json:"setupErr,omitempty"`
	HookExitCode  int                   `json:"hookExitCode"`
	HookStdout    string                `json:"hookStdout,omitempty"`
	HookStderr    string                `json:"hookStderr,omitempty"`
	ActionErr     string                `json:"actionErr,omitempty"`
	Files         map[string]string     `json:"files,omitempty"`
	MissingFiles  []string              `json:"missingFiles,omitempty"`
	StatFS        map[string]statFSInfo `json:"statfs,omitempty"`
	MountInfo     []string              `json:"mountInfo,omitempty"`
}

func runMountNSHelper() int {
	raw, err := io.ReadAll(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "read helper spec: %v\n", err)
		return 2
	}
	var spec mountNSHelperSpec
	if err := json.Unmarshal(raw, &spec); err != nil {
		fmt.Fprintf(os.Stderr, "decode helper spec: %v\n", err)
		return 2
	}

	var res mountNSHelperResult
	emit := func() int {
		b, _ := json.Marshal(res)
		_, _ = os.Stdout.Write(b)
		return 0
	}

	if !spec.SkipSlaveRoot {
		if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_SLAVE, ""); err != nil {
			res.SetupErr = fmt.Sprintf("make / slave: %v", err)
			return emit()
		}
	}

	rootfs := spec.RootfsPath
	if rootfs == "" {
		rootfs = filepath.Join(spec.BundleDir, "rootfs")
	}
	if !spec.SkipBindRootfs {
		if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			res.SetupErr = fmt.Sprintf("bind rootfs %s: %v", rootfs, err)
			return emit()
		}
	}

	// Simulate runc's /dev and /dev/shm mounts when requested.
	if spec.InitialShmSize != "" {
		devDir := filepath.Join(rootfs, "dev")
		if err := os.MkdirAll(devDir, 0o755); err != nil {
			res.SetupErr = fmt.Sprintf("mkdir dev: %v", err)
			return emit()
		}
		if err := unix.Mount("tmpfs", devDir, "tmpfs", 0, "size=4m"); err != nil {
			res.SetupErr = fmt.Sprintf("mount dev: %v", err)
			return emit()
		}
		shmDir := filepath.Join(devDir, "shm")
		if err := os.MkdirAll(shmDir, 0o755); err != nil {
			res.SetupErr = fmt.Sprintf("mkdir shm: %v", err)
			return emit()
		}
		if err := unix.Mount("tmpfs", shmDir, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "size="+spec.InitialShmSize); err != nil {
			res.SetupErr = fmt.Sprintf("mount shm: %v", err)
			return emit()
		}
	}

	if spec.SetupShadowedVar {
		if err := os.MkdirAll(filepath.Join(rootfs, "var/cache"), 0o755); err != nil {
			res.SetupErr = fmt.Sprintf("mkdir var/cache: %v", err)
			return emit()
		}
		if err := unix.Mount("tmpfs", filepath.Join(rootfs, "var/cache"), "tmpfs", 0, "size=1m"); err != nil {
			res.SetupErr = fmt.Sprintf("mount var/cache: %v", err)
			return emit()
		}
		if err := unix.Mount("tmpfs", filepath.Join(rootfs, "var"), "tmpfs", 0, "size=1m"); err != nil {
			res.SetupErr = fmt.Sprintf("mount var: %v", err)
			return emit()
		}
		if err := os.WriteFile(filepath.Join(rootfs, "var/visible.txt"), []byte("var-visible"), 0o644); err != nil {
			res.SetupErr = fmt.Sprintf("write var/visible.txt: %v", err)
			return emit()
		}
	}

	// Apply extra mounts in exact order (emulating runc applying OCI spec.Mounts).
	for _, m := range spec.ExtraMounts {
		rel := strings.TrimPrefix(filepath.Clean(m.Destination), "/")
		target := filepath.Join(rootfs, rel)
		if m.Type == "tmpfs" {
			if err := os.MkdirAll(target, 0o755); err != nil {
				res.SetupErr = fmt.Sprintf("mkdir tmpfs target %s: %v", target, err)
				return emit()
			}
			if err := unix.Mount("tmpfs", target, "tmpfs", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_RELATIME, "size=8m"); err != nil {
				res.SetupErr = fmt.Sprintf("mount tmpfs %s: %v", target, err)
				return emit()
			}
			continue
		}
		if m.IsFile {
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				res.SetupErr = fmt.Sprintf("mkdir parent %s: %v", target, err)
				return emit()
			}
			if _, err := os.Lstat(target); errors.Is(err, os.ErrNotExist) {
				if err := os.WriteFile(target, nil, 0o644); err != nil {
					res.SetupErr = fmt.Sprintf("touch mount target %s: %v", target, err)
					return emit()
				}
			}
		} else {
			if err := os.MkdirAll(target, 0o755); err != nil {
				res.SetupErr = fmt.Sprintf("mkdir bind target %s: %v", target, err)
				return emit()
			}
		}
		if err := unix.Mount(m.Source, target, "", unix.MS_BIND, ""); err != nil {
			res.SetupErr = fmt.Sprintf("bind mount %s -> %s: %v", m.Source, target, err)
			return emit()
		}
		if slices.Contains(m.Options, "ro") {
			if err := unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY, ""); err != nil {
				res.SetupErr = fmt.Sprintf("remount ro %s: %v", target, err)
				return emit()
			}
		}
	}

	// Execute the real installed OCI hook binary.
	hookStdin := spec.HookStdin
	if hookStdin == "" {
		b, _ := json.Marshal(map[string]string{"bundle": spec.BundleDir})
		hookStdin = string(b)
	}
	hookArgs := spec.HookArgs
	if len(hookArgs) > 0 && hookArgs[0] == spec.HookPath {
		hookArgs = hookArgs[1:]
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, spec.HookPath, hookArgs...)
	if len(spec.HookEnv) > 0 {
		cmd.Env = spec.HookEnv
	}
	cmd.Stdin = strings.NewReader(hookStdin)
	var hOut, hErr bytes.Buffer
	cmd.Stdout = &hOut
	cmd.Stderr = &hErr
	runErr := cmd.Run()
	res.HookStdout = hOut.String()
	res.HookStderr = hErr.String()
	if runErr != nil {
		var ee *exec.ExitError
		if errors.As(runErr, &ee) {
			res.HookExitCode = ee.ExitCode()
		} else {
			res.HookExitCode = -1
			res.HookStderr += "\nexec error: " + runErr.Error()
		}
		return emit()
	}

	// Perform post-hook workload operations inside the assembled overlay rootfs.
	if len(spec.ReadFiles) > 0 {
		res.Files = make(map[string]string, len(spec.ReadFiles))
		for _, rel := range spec.ReadFiles {
			p := filepath.Join(rootfs, rel)
			data, err := os.ReadFile(p)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					res.MissingFiles = append(res.MissingFiles, rel)
					continue
				}
				res.ActionErr = fmt.Sprintf("read %s: %v", rel, err)
				return emit()
			}
			res.Files[rel] = string(data)
		}
	}
	for rel, content := range spec.WriteFiles {
		p := filepath.Join(rootfs, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			res.ActionErr = fmt.Sprintf("mkdir for write %s: %v", rel, err)
			return emit()
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			res.ActionErr = fmt.Sprintf("write %s: %v", rel, err)
			return emit()
		}
	}
	for _, rel := range spec.RemoveFiles {
		p := filepath.Join(rootfs, rel)
		if err := os.RemoveAll(p); err != nil {
			res.ActionErr = fmt.Sprintf("remove %s: %v", rel, err)
			return emit()
		}
	}
	if len(spec.StatFSPaths) > 0 {
		res.StatFS = make(map[string]statFSInfo, len(spec.StatFSPaths))
		for _, rel := range spec.StatFSPaths {
			p := filepath.Join(rootfs, rel)
			var st unix.Statfs_t
			if err := unix.Statfs(p, &st); err != nil {
				res.ActionErr = fmt.Sprintf("statfs %s: %v", rel, err)
				return emit()
			}
			res.StatFS[rel] = statFSInfo{
				Type:  int64(st.Type),
				Bytes: int64(st.Blocks) * int64(st.Bsize),
			}
		}
	}
	if spec.CheckMountInfo {
		if data, err := os.ReadFile("/proc/self/mountinfo"); err == nil {
			for line := range strings.SplitSeq(string(data), "\n") {
				if strings.Contains(line, rootfs) || strings.Contains(line, ".overlay-nri-stage") {
					res.MountInfo = append(res.MountInfo, line)
				}
			}
		}
	}
	return emit()
}

func runInMountNS(t *testing.T, spec mountNSHelperSpec) mountNSHelperResult {
	t.Helper()
	raw, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal helper spec: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0])
	cmd.Env = append(os.Environ(), mountNSHelperEnv+"=1")
	cmd.Stdin = bytes.NewReader(raw)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Cloneflags: unix.CLONE_NEWNS,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("mountns helper failed: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	var res mountNSHelperResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode mountns helper result: %v\nraw: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if res.SetupErr != "" {
		t.Fatalf("mountns helper setup error: %s", res.SetupErr)
	}
	return res
}

func requireLinuxRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("Linux kernel E2E tests require root (CAP_SYS_ADMIN)")
	}
}

func mountTmpfsDir(t *testing.T, dir, opts string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", dir, err)
	}
	if err := unix.Mount("tmpfs", dir, "tmpfs", 0, opts); err != nil {
		t.Fatalf("mount tmpfs %s: %v", dir, err)
	}
	t.Cleanup(func() {
		_ = unix.Unmount(dir, unix.MNT_DETACH)
	})
}

func writeBundle(t *testing.T, bundleDir string, cfgJSON string, baseFiles map[string]string) string {
	t.Helper()
	rootfs := filepath.Join(bundleDir, "rootfs")
	if err := os.MkdirAll(rootfs, 0o755); err != nil {
		t.Fatalf("mkdir rootfs: %v", err)
	}
	if cfgJSON == "" {
		cfgJSON = `{"root":{"path":"rootfs"}}`
	}
	if err := os.WriteFile(filepath.Join(bundleDir, "config.json"), []byte(cfgJSON), 0o644); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	for rel, content := range baseFiles {
		p := filepath.Join(rootfs, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatalf("mkdir base file %s: %v", rel, err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatalf("write base file %s: %v", rel, err)
		}
	}
	return rootfs
}

func toHelperMounts(apiMounts []*api.Mount, fileDsts map[string]bool) []helperMount {
	out := make([]helperMount, 0, len(apiMounts))
	for _, m := range apiMounts {
		out = append(out, helperMount{
			Destination: m.GetDestination(),
			Source:      m.GetSource(),
			Type:        m.GetType(),
			Options:     slices.Clone(m.GetOptions()),
			IsFile:      fileDsts[m.GetDestination()],
		})
	}
	return out
}

func TestE2E_Linux_TwoPhaseFullLifecycle(t *testing.T) {
	requireLinuxRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfsDir(t, work, "size=64m")
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatalf("make work private: %v", err)
	}

	// Construct realistic kubelet pod volume directory hierarchy.
	kubeletDir := filepath.Join(work, "kubelet")
	const podUID = "uid-full-e2e"
	rootDisk := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~csi", "pvc-root", "mount")
	mountTmpfsDir(t, rootDisk, "size=32m")

	extra0 := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~csi", "pvc-layer0", "mount")
	extra1 := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~csi", "pvc-layer1", "mount")
	for _, d := range []string{extra0, extra1} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(extra0, "layer.txt"), []byte("from-extra0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra0, "extra0-only.txt"), []byte("e0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra1, "layer.txt"), []byte("from-extra1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extra1, "extra1-over-base.txt"), []byte("from-extra1"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Host bind sources for container submounts (including nested mounts beneath ephemeral /tmp and /run).
	hostsFile := filepath.Join(work, "host-hosts")
	if err := os.WriteFile(hostsFile, []byte("127.0.0.1 e2e-box\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	saDir := filepath.Join(work, "sa-projected")
	tmpSubDir := filepath.Join(work, "tmp-sub")
	runSockDir := filepath.Join(work, "run-sock")
	gpuFile := filepath.Join(work, "libcuda.so")
	for _, d := range []string{saDir, tmpSubDir, runSockDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(saDir, "token"), []byte("jwt-token-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tmpSubDir, "child.txt"), []byte("tmp-child-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runSockDir, "sock.txt"), []byte("run-child-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(gpuFile, []byte("gpu-driver-so"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Start real overlay-nri daemon connected to real NRI runtime adaptation.
	hookPath := filepath.Join(work, "bin", "overlay-nri")
	readyFile := filepath.Join(work, "ready")
	liveFile := filepath.Join(work, "live")
	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath:      nri.SocketPath(),
		HookPath:        hookPath,
		ReadyFile:       readyFile,
		LiveFile:        liveFile,
		KubeletDir:      kubeletDir,
		InjectStatusEnv: boolPtr(true),
	})
	dp.WaitForReady(10 * time.Second)

	// Verify --preflight CLI in both JSON and text format against live socket + installed hook binary.
	code, outJSON, errOut := runCLI(t, hookPath, nil, "--preflight", "--socket-path="+nri.SocketPath(), "--hook-path="+hookPath, "--log-format=json")
	if code != 0 {
		t.Fatalf("--preflight JSON exited %d (stdout=%s stderr=%s)", code, outJSON, errOut)
	}
	var preflightRep overlay.PreflightReport
	if err := json.Unmarshal([]byte(outJSON), &preflightRep); err != nil {
		t.Fatalf("decode preflight JSON: %v\n%s", err, outJSON)
	}
	if !preflightRep.OK || len(preflightRep.Checks) != 6 {
		t.Fatalf("unexpected preflight report: %+v", preflightRep)
	}
	code, outText, _ := runCLI(t, hookPath, nil, "--preflight", "--socket-path="+nri.SocketPath(), "--hook-path="+hookPath)
	if code != 0 || !strings.Contains(outText, "ok=true") {
		t.Fatalf("--preflight text = (code=%d, out=%q)", code, outText)
	}
	// Verify --preflight failure & warn CLI contracts (missing socket -> fail/exit 1; missing hook in writable dir -> warn).
	if code, missOut, _ := runCLI(t, hookPath, nil, "--preflight", "--socket-path="+filepath.Join(work, "absent.sock"), "--hook-path="+hookPath, "--log-format=json"); code != 1 || !strings.Contains(missOut, `"ok": false`) {
		t.Fatalf("--preflight missing socket = (code=%d out=%s)", code, missOut)
	}
	if code, warnOut, _ := runCLI(t, hookPath, nil, "--preflight", "--socket-path="+nri.SocketPath(), "--hook-path="+filepath.Join(work, "future-hook"), "--log-format=json"); code != 0 || !strings.Contains(warnOut, `"status": "warn"`) {
		t.Fatalf("--preflight missing hook writable parent = (code=%d out=%s)", code, warnOut)
	}

	// Run --inspect on uninitialized rootdisk: must succeed strictly read-only without creating .meta/.
	code, inspectEmpty, errOut := runCLI(t, hookPath, nil, "--inspect", "--rootdisk="+rootDisk)
	if code != 0 {
		t.Fatalf("--inspect empty exited %d: %s", code, errOut)
	}
	var emptyRep overlay.InspectReport
	if err := json.Unmarshal([]byte(inspectEmpty), &emptyRep); err != nil {
		t.Fatalf("decode empty inspect: %v", err)
	}
	if emptyRep.MetaPresent || emptyRep.UpperExists || emptyRep.WorkExists {
		t.Fatalf("expected empty inspect report, got %+v", emptyRep)
	}
	if _, err := os.Stat(filepath.Join(rootDisk, overlay.MetaDir)); !os.IsNotExist(err) {
		t.Fatalf("--inspect mutated uninitialized rootdisk: %v", err)
	}

	const dig1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	makePod := func() *api.PodSandbox {
		return &api.PodSandbox{
			Id: "pod-full-1", Uid: podUID, Namespace: "default", Name: "ws",
			Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "workspace":          "/mnt/.overlay-rootdisk",
				overlay.AnnotationSubDirPrefix + "workspace":         "containers/ws",
				overlay.AnnotationLowerMountsPrefix + "workspace":    "/opt/layer0,/opt/layer1",
				overlay.AnnotationEphemeralPathsPrefix + "workspace": "/run,/tmp",
				overlay.AnnotationShmSizePrefix + "workspace":        "8Mi",
				overlay.AnnotationResetGenerationPrefix + "workspace": "gen-1",
			},
		}
	}
	makeCtr := func(id string) *api.Container {
		return &api.Container{
			Id: id, PodSandboxId: "pod-full-1", Name: "workspace",
			Image: &api.Image{Name: "ubuntu:24.04", Digest: dig1},
			Mounts: []*api.Mount{
				{Destination: "/mnt/.overlay-rootdisk", Source: rootDisk, Type: "bind"},
				{Destination: "/opt/layer0", Source: extra0, Type: "bind", Options: []string{"ro"}},
				{Destination: "/opt/layer1", Source: extra1, Type: "bind", Options: []string{"ro"}},
				{Destination: "/etc/hosts", Source: hostsFile, Type: "bind"},
				{Destination: "/lib/libcuda.so", Source: gpuFile, Type: "bind", Options: []string{"ro"}},
				{Destination: "/var/run/secrets/kubernetes.io/serviceaccount", Source: saDir, Type: "bind", Options: []string{"ro"}},
				{Destination: "/run/app/sock", Source: runSockDir, Type: "bind"},
				{Destination: "/tmp/sub", Source: tmpSubDir, Type: "bind"},
			},
		}
	}
	makeBundle := func(name string) (string, string) {
		bdir := filepath.Join(work, name)
		rfs := writeBundle(t, bdir, "", map[string]string{
			"etc/base.txt":         "base-image-content",
			"etc/to-delete.txt":    "remove-me",
			"layer.txt":            "from-base",
			"extra1-over-base.txt": "from-base",
			"usr/lib/.keep":        "",
			"run/.keep":            "",
		})
		// Standard Ubuntu/Debian usrmerge /lib -> usr/lib and /var/run -> /run symlinks.
		if err := os.Symlink("usr/lib", filepath.Join(rfs, "lib")); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(rfs, "var"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/run", filepath.Join(rfs, "var/run")); err != nil {
			t.Fatal(err)
		}
		return bdir, rfs
	}

	// Phase 1 + Phase 2: Container Launch #1.
	pod := makePod()
	ctr1 := makeCtr("ctr-1")
	resp1, err := nri.CreateContainer(t.Context(), pod, ctr1)
	if err != nil {
		t.Fatalf("NRI CreateContainer #1: %v", err)
	}
	hook1 := resp1.GetAdjust().GetHooks().GetCreateContainer()[0]
	bundle1, rootfs1 := makeBundle("bundle-1")

	res1 := runInMountNS(t, mountNSHelperSpec{
		BundleDir:        bundle1,
		RootfsPath:       rootfs1,
		HookPath:         hook1.GetPath(),
		HookArgs:         hook1.GetArgs(),
		HookEnv:          hook1.GetEnv(),
		InitialShmSize:   "64m",
		SetupShadowedVar: true,
		ExtraMounts: toHelperMounts(ctr1.GetMounts(), map[string]bool{
			"/etc/hosts":      true,
			"/lib/libcuda.so": true,
		}),
		ReadFiles: []string{
			"etc/base.txt",
			"etc/hosts",
			"lib/libcuda.so",
			"var/visible.txt",
			"var/run/secrets/kubernetes.io/serviceaccount/token",
			"run/app/sock/sock.txt",
			"tmp/sub/child.txt",
			"layer.txt",
			"extra0-only.txt",
			"extra1-over-base.txt",
		},
		WriteFiles: map[string]string{
			"app/persisted.txt": "survives-restart",
			"extra0-only.txt":   "copied-up-write",
			"tmp/ephemeral.txt": "vanishes-on-restart",
			"run/ephemeral.pid": "1234",
		},
		RemoveFiles:    []string{"etc/to-delete.txt"},
		StatFSPaths:    []string{"dev/shm", "tmp", "run"},
		CheckMountInfo: true,
	})
	if res1.HookExitCode != 0 || res1.ActionErr != "" {
		t.Fatalf("launch #1 failed: exit=%d stderr=%q actionErr=%q", res1.HookExitCode, res1.HookStderr, res1.ActionErr)
	}

	// Verify all reads, layer precedence, child mounts, usrmerge mount, and shadowed /var mount.
	wantReads := map[string]string{
		"etc/base.txt":                                       "base-image-content",
		"etc/hosts":                                          "127.0.0.1 e2e-box\n",
		"lib/libcuda.so":                                     "gpu-driver-so",
		"var/visible.txt":                                    "var-visible",
		"var/run/secrets/kubernetes.io/serviceaccount/token": "jwt-token-ok",
		"run/app/sock/sock.txt":                              "run-child-ok",
		"tmp/sub/child.txt":                                  "tmp-child-ok",
		"layer.txt":                                          "from-extra0",
		"extra0-only.txt":                                    "e0",
		"extra1-over-base.txt":                               "from-extra1",
	}
	for k, want := range wantReads {
		if got := res1.Files[k]; got != want {
			t.Fatalf("launch #1 read %s = %q, want %q", k, got, want)
		}
	}

	// Verify /dev/shm resized to exact 8MiB, and /tmp + /run are tmpfs.
	if got := res1.StatFS["dev/shm"].Bytes; got != 8<<20 {
		t.Fatalf("/dev/shm size = %d, want %d", got, 8<<20)
	}
	for _, ep := range []string{"tmp", "run"} {
		if got := res1.StatFS[ep].Type; got != unix.TMPFS_MAGIC {
			t.Fatalf("/%s fs type = %#x, want TMPFS_MAGIC (%#x)", ep, got, unix.TMPFS_MAGIC)
		}
	}

	// Verify overlay mount uses userxattr and no mount target points at .overlay-nri-stage.
	foundOverlayUserxattr := false
	for _, line := range res1.MountInfo {
		fields := strings.Fields(line)
		if len(fields) >= 5 && strings.Contains(fields[4], ".overlay-nri-stage") {
			t.Fatalf("orphan .overlay-nri-stage mount still in mountinfo: %s", line)
		}
		if strings.Contains(line, " - overlay ") && strings.Contains(line, "userxattr") {
			foundOverlayUserxattr = true
		}
	}
	if !foundOverlayUserxattr {
		t.Fatalf("expected userxattr overlay mount in mountinfo: %v", res1.MountInfo)
	}
	if _, err := os.Lstat(filepath.Join(bundle1, ".overlay-nri-stage")); !os.IsNotExist(err) {
		t.Fatalf("orphan .overlay-nri-stage dir remained in bundle1: err=%v", err)
	}

	// Verify copy-up landed in subdir upper/, lower layer extra0 untouched, ephemeral writes did NOT land in upper/.
	subdirUpper := filepath.Join(rootDisk, "containers/ws", overlay.UpperDir)
	if b, err := os.ReadFile(filepath.Join(subdirUpper, "app/persisted.txt")); err != nil || string(b) != "survives-restart" {
		t.Fatalf("upper persisted file = %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(subdirUpper, "extra0-only.txt")); err != nil || string(b) != "copied-up-write" {
		t.Fatalf("upper copied-up file = %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(filepath.Join(extra0, "extra0-only.txt")); err != nil || string(b) != "e0" {
		t.Fatalf("read-only lower layer extra0 was mutated: %q err=%v", string(b), err)
	}
	for _, eph := range []string{"tmp/ephemeral.txt", "run/ephemeral.pid"} {
		if _, err := os.Lstat(filepath.Join(subdirUpper, eph)); !os.IsNotExist(err) {
			t.Fatalf("ephemeral write %s leaked into persistent upper/!", eph)
		}
	}

	// Verify --inspect CLI accurately summarizes persistent subdir state.
	code, inspectJSON, errOut := runCLI(t, hookPath, nil, "--inspect", "--rootdisk="+rootDisk, "--subdir=containers/ws")
	if code != 0 {
		t.Fatalf("--inspect subdir exited %d: %s", code, errOut)
	}
	var rep overlay.InspectReport
	if err := json.Unmarshal([]byte(inspectJSON), &rep); err != nil {
		t.Fatalf("decode inspect JSON: %v\n%s", err, inspectJSON)
	}
	if !rep.MetaPresent || rep.Meta == nil || rep.Meta.ImageDigest != dig1 || rep.Meta.ResetGeneration != "gen-1" ||
		rep.Meta.XattrNamespace != overlay.XattrNamespaceUser || rep.UpperFiles < 2 || rep.UpperWhiteouts < 1 || rep.ResetTrash != 0 {
		t.Fatalf("unexpected inspect report: %+v (meta=%+v)", rep, rep.Meta)
	}

	// Container Restart #2: stop ctr-1, launch ctr-2 on a brand-new bundle -> persisted state & whiteouts survive, ephemeral files gone!
	if _, err := nri.StopContainer(t.Context(), pod, ctr1); err != nil {
		t.Fatalf("StopContainer #1: %v", err)
	}
	ctr2 := makeCtr("ctr-2")
	resp2, err := nri.CreateContainer(t.Context(), pod, ctr2)
	if err != nil {
		t.Fatalf("NRI CreateContainer #2: %v", err)
	}
	hook2 := resp2.GetAdjust().GetHooks().GetCreateContainer()[0]
	bundle2, rootfs2 := makeBundle("bundle-2")

	res2 := runInMountNS(t, mountNSHelperSpec{
		BundleDir:      bundle2,
		RootfsPath:     rootfs2,
		HookPath:       hook2.GetPath(),
		HookArgs:       hook2.GetArgs(),
		HookEnv:        hook2.GetEnv(),
		InitialShmSize: "64m",
		ExtraMounts: toHelperMounts(ctr2.GetMounts(), map[string]bool{
			"/etc/hosts":      true,
			"/lib/libcuda.so": true,
		}),
		ReadFiles: []string{
			"app/persisted.txt",
			"extra0-only.txt",
			"etc/to-delete.txt",
			"tmp/ephemeral.txt",
			"run/ephemeral.pid",
		},
	})
	if res2.HookExitCode != 0 || res2.ActionErr != "" {
		t.Fatalf("restart #2 failed: exit=%d stderr=%q actionErr=%q", res2.HookExitCode, res2.HookStderr, res2.ActionErr)
	}
	if res2.Files["app/persisted.txt"] != "survives-restart" || res2.Files["extra0-only.txt"] != "copied-up-write" {
		t.Fatalf("persisted files did not survive restart: %v", res2.Files)
	}
	for _, shouldBeGone := range []string{"etc/to-delete.txt", "tmp/ephemeral.txt", "run/ephemeral.pid"} {
		if !slices.Contains(res2.MissingFiles, shouldBeGone) {
			t.Fatalf("expected %s to be absent on restart #2 (missing=%v files=%v)", shouldBeGone, res2.MissingFiles, res2.Files)
		}
	}

	dp.StopGracefully(syscall.SIGTERM)
}

func TestE2E_Linux_ResetDigestMismatchAndVolatile(t *testing.T) {
	requireLinuxRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfsDir(t, work, "size=64m")
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}

	kubeletDir := filepath.Join(work, "kubelet")
	const podUID = "uid-state-e2e"
	rootDisk := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~csi", "pvc-1", "mount")
	mountTmpfsDir(t, rootDisk, "size=32m")

	hookPath := filepath.Join(work, "bin", "overlay-nri")
	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath: nri.SocketPath(),
		HookPath:   hookPath,
		ReadyFile:  filepath.Join(work, "ready"),
		LiveFile:   filepath.Join(work, "live"),
		KubeletDir: kubeletDir,
	})
	dp.WaitForReady(10 * time.Second)

	const (
		dig1 = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		dig2 = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		dig3 = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
	)

	stepNum := 0
	launch := func(anns map[string]string, image, digest string, writeFiles map[string]string, readFiles []string) (mountNSHelperResult, string) {
		stepNum++
		podID := fmt.Sprintf("pod-s%d", stepNum)
		pod := &api.PodSandbox{
			Id: podID, Uid: podUID, Namespace: "default", Name: podID,
			Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
		}
		for k, v := range anns {
			pod.Annotations[k] = v
		}
		ctr := &api.Container{
			Id: fmt.Sprintf("ctr-s%d", stepNum), PodSandboxId: podID, Name: "app",
			Image:  &api.Image{Name: image, Digest: digest},
			Mounts: []*api.Mount{{Destination: "/mnt/root", Source: rootDisk, Type: "bind"}},
		}
		resp, err := nri.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("step %d NRI CreateContainer: %v", stepNum, err)
		}
		defer func() { _ = nri.RemovePodSandbox(t.Context(), pod) }()
		h := resp.GetAdjust().GetHooks().GetCreateContainer()[0]
		bdir := filepath.Join(work, fmt.Sprintf("bundle-%d", stepNum))
		rfs := writeBundle(t, bdir, "", map[string]string{"base.txt": "v"})
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir:      bdir,
			RootfsPath:     rfs,
			HookPath:       h.GetPath(),
			HookArgs:       h.GetArgs(),
			HookEnv:        h.GetEnv(),
			WriteFiles:     writeFiles,
			ReadFiles:      readFiles,
			CheckMountInfo: true,
		})
		return res, bdir
	}

	inspect := func() overlay.InspectReport {
		code, out, errOut := runCLI(t, hookPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect failed (%d): %s", code, errOut)
		}
		var rep overlay.InspectReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("decode inspect: %v", err)
		}
		return rep
	}

	// 1. Initial launch with reset-generation=gen-1 writes data.
	res, _ := launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "gen-1",
	}, "ubuntu:24.04", dig1, map[string]string{"keep.txt": "v1"}, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("step 1 failed: %s", res.HookStderr)
	}
	if rep := inspect(); rep.Meta.RebaseCount != 0 || rep.Meta.ResetGeneration != "gen-1" {
		t.Fatalf("step 1 meta = %+v", rep.Meta)
	}

	// 2. Same reset-generation=gen-1 is idempotent and preserves keep.txt.
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "gen-1",
	}, "ubuntu:24.04", dig1, nil, []string{"keep.txt"})
	if res.HookExitCode != 0 || res.Files["keep.txt"] != "v1" {
		t.Fatalf("step 2 idempotent failed: exit=%d files=%v stderr=%s", res.HookExitCode, res.Files, res.HookStderr)
	}

	// 3. Digest mismatch with default on-digest-mismatch=fail rejects and preserves keep.txt & leaves no stage dir.
	res, bdir3 := launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "gen-1",
	}, "ubuntu:24.04", dig2, nil, nil)
	if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "digest mismatch") {
		t.Fatalf("step 3 expected digest mismatch failure, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}
	if _, err := os.Lstat(filepath.Join(bdir3, ".overlay-nri-stage")); !os.IsNotExist(err) {
		t.Fatalf("step 3 left orphan .overlay-nri-stage")
	}
	if b, err := os.ReadFile(filepath.Join(rootDisk, overlay.UpperDir, "keep.txt")); err != nil || string(b) != "v1" {
		t.Fatalf("step 3 fail mode altered keep.txt: %q err=%v", string(b), err)
	}

	// 4. Digest mismatch with on-digest-mismatch=allow keeps upper/, updates digest, bumps rebaseCount=1, warns on stderr.
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app":  "gen-1",
		overlay.AnnotationOnDigestMismatchPrefix + "app": "allow",
	}, "ubuntu:24.04-v2", dig2, nil, []string{"keep.txt"})
	if res.HookExitCode != 0 || res.Files["keep.txt"] != "v1" || !strings.Contains(res.HookStderr, "warning") {
		t.Fatalf("step 4 allow failed: exit=%d files=%v stderr=%q", res.HookExitCode, res.Files, res.HookStderr)
	}
	if rep := inspect(); rep.Meta.RebaseCount != 1 || rep.Meta.ImageDigest != dig2 {
		t.Fatalf("step 4 meta = %+v", rep.Meta)
	}

	// 5. Digest mismatch with on-digest-mismatch=reset wipes upper/, pins dig3, bumps rebaseCount=2, zero trash left.
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app":  "gen-1",
		overlay.AnnotationOnDigestMismatchPrefix + "app": "reset",
	}, "alpine:3.21", dig3, map[string]string{"after-reset.txt": "fresh"}, []string{"keep.txt"})
	if res.HookExitCode != 0 || !slices.Contains(res.MissingFiles, "keep.txt") {
		t.Fatalf("step 5 reset failed: exit=%d missing=%v stderr=%q", res.HookExitCode, res.MissingFiles, res.HookStderr)
	}
	if rep := inspect(); rep.Meta.RebaseCount != 2 || rep.Meta.ImageDigest != dig3 || rep.ResetTrash != 0 {
		t.Fatalf("step 5 inspect = %+v meta=%+v", rep, rep.Meta)
	}

	// 6. Advance reset-generation=gen-2 wipes upper/ and bumps rebaseCount=3.
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "gen-2",
	}, "alpine:3.21", dig3, nil, []string{"after-reset.txt"})
	if res.HookExitCode != 0 || !slices.Contains(res.MissingFiles, "after-reset.txt") {
		t.Fatalf("step 6 gen-2 failed: exit=%d missing=%v stderr=%q", res.HookExitCode, res.MissingFiles, res.HookStderr)
	}
	if rep := inspect(); rep.Meta.RebaseCount != 3 || rep.Meta.ResetGeneration != "gen-2" {
		t.Fatalf("step 6 meta = %+v", rep.Meta)
	}

	// 7. Volatile mode: first mount succeeds with volatile in mountinfo and marks work/incompat/volatile/dirty;
	// remount without advancing reset-generation fails with EINVAL + helpful hint; advancing reset-generation clears dirty work/ and succeeds!
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "vol-1",
		overlay.AnnotationVolatilePrefix + "app":        "true",
	}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("step 7a volatile first mount failed: %s", res.HookStderr)
	}
	hasVolatileOpt := false
	for _, line := range res.MountInfo {
		if strings.Contains(line, " - overlay ") && strings.Contains(line, "volatile") {
			hasVolatileOpt = true
		}
	}
	if !hasVolatileOpt {
		t.Fatalf("expected volatile option in mountinfo: %v", res.MountInfo)
	}
	if _, err := os.Stat(filepath.Join(rootDisk, overlay.WorkDir, "work", "incompat", "volatile", "dirty")); err != nil {
		t.Fatalf("expected kernel to create work/work/incompat/volatile/dirty: %v", err)
	}

	// Remount volatile with same generation fails (even with empty upper/!).
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "vol-1",
		overlay.AnnotationVolatilePrefix + "app":        "true",
	}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "work/incompat/volatile/dirty") {
		t.Fatalf("step 7b volatile remount should fail with dirty hint, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}

	// Advancing reset-generation=vol-2 cleans dirty work/ and succeeds!
	res, _ = launch(map[string]string{
		overlay.AnnotationResetGenerationPrefix + "app": "vol-2",
		overlay.AnnotationVolatilePrefix + "app":        "true",
	}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("step 7c volatile remount after gen bump failed: %s", res.HookStderr)
	}

	// 8. Legacy xattrNamespace:"trusted" and corrupt base-image.json:
	// rejected without --reset, recovered cleanly with reset=true!
	metaPath := filepath.Join(rootDisk, overlay.MetaDir, overlay.BaseImageFile)
	if err := os.WriteFile(metaPath, []byte(`{"imageRef":"alpine:3.21","imageDigest":"`+dig3+`","xattrNamespace":"trusted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ = launch(nil, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "xattrNamespace") {
		t.Fatalf("expected xattrNamespace=trusted rejection without reset, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}
	res, _ = launch(map[string]string{overlay.AnnotationResetPrefix + "app": "true"}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("expected reset=true to recover xattrNamespace=trusted volume, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}
	if rep := inspect(); !rep.MetaPresent || rep.Meta.XattrNamespace != overlay.XattrNamespaceUser {
		t.Fatalf("meta after trusted recovery = %+v", rep.Meta)
	}

	// Advancing reset-generation also recovers legacy xattrNamespace:"trusted".
	if err := os.WriteFile(metaPath, []byte(`{"imageRef":"alpine:3.21","imageDigest":"`+dig3+`","resetGeneration":"legacy-1","xattrNamespace":"trusted"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ = launch(map[string]string{overlay.AnnotationResetGenerationPrefix + "app": "legacy-2"}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("expected reset-generation bump to recover trusted xattrNamespace, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}
	if rep := inspect(); !rep.MetaPresent || rep.Meta.XattrNamespace != overlay.XattrNamespaceUser || rep.Meta.ResetGeneration != "legacy-2" {
		t.Fatalf("meta after trusted reset-generation recovery = %+v", rep.Meta)
	}

	// Corrupt JSON metadata: rejected without reset, recovered with reset=true.
	if err := os.WriteFile(metaPath, []byte(`{corrupt-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	res, _ = launch(nil, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode == 0 {
		t.Fatalf("expected corrupt base-image.json rejection without reset")
	}
	res, _ = launch(map[string]string{overlay.AnnotationResetPrefix + "app": "true"}, "alpine:3.21", dig3, nil, nil)
	if res.HookExitCode != 0 {
		t.Fatalf("expected reset=true to recover corrupt base-image.json, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
	}

	dp.StopGracefully(syscall.SIGTERM)
}

func TestE2E_Linux_UserNSAndMultiContainerSubdir(t *testing.T) {
	requireLinuxRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfsDir(t, work, "size=64m")
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}
	kubeletDir := filepath.Join(work, "kubelet")
	const podUID = "uid-userns-e2e"
	rootDisk := filepath.Join(kubeletDir, "pods", podUID, "volumes", "kubernetes.io~csi", "pvc-shared", "mount")
	mountTmpfsDir(t, rootDisk, "size=32m")

	hookPath := filepath.Join(work, "bin", "overlay-nri")
	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath: nri.SocketPath(),
		HookPath:   hookPath,
		ReadyFile:  filepath.Join(work, "ready"),
		LiveFile:   filepath.Join(work, "live"),
		KubeletDir: kubeletDir,
	})
	dp.WaitForReady(10 * time.Second)

	const dig = "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd"
	pod := &api.PodSandbox{
		Id: "pod-multi", Uid: podUID, Namespace: "default", Name: "multi",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "worker":           "/mnt/root",
			overlay.AnnotationSubDirPrefix + "worker":          "containers/worker",
			overlay.AnnotationShmSizePercentPrefix + "worker":  "50",
			overlay.AnnotationMountPrefix + "sidecar":          "/mnt/root",
			overlay.AnnotationSubDirPrefix + "sidecar":         "containers/sidecar",
		},
	}

	// Launch worker (with userns UID/GID mappings and 32Mi memory limit -> 16Mi /dev/shm) and sidecar concurrently!
	ctrWorker := &api.Container{
		Id: "ctr-worker", PodSandboxId: pod.Id, Name: "worker",
		Image:  &api.Image{Name: "ubuntu:24.04", Digest: dig},
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: rootDisk, Type: "bind"}},
		Linux: &api.LinuxContainer{
			Resources: &api.LinuxResources{
				Memory: &api.LinuxMemory{Limit: api.Int64(32 << 20)},
			},
		},
	}
	ctrSidecar := &api.Container{
		Id: "ctr-sidecar", PodSandboxId: pod.Id, Name: "sidecar",
		Image:  &api.Image{Name: "alpine:3.21", Digest: dig},
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: rootDisk, Type: "bind"}},
	}

	respW, err := nri.CreateContainer(t.Context(), pod, ctrWorker)
	if err != nil {
		t.Fatalf("CreateContainer worker: %v", err)
	}
	respS, err := nri.CreateContainer(t.Context(), pod, ctrSidecar)
	if err != nil {
		t.Fatalf("CreateContainer sidecar: %v", err)
	}

	usernsCfg := `{
  "root": {"path": "rootfs"},
  "linux": {
    "uidMappings": [{"containerID": 0, "hostID": 100000, "size": 65536}],
    "gidMappings": [{"containerID": 0, "hostID": 200000, "size": 65536}]
  }
}`
	bWorker := filepath.Join(work, "bundle-worker")
	rWorker := writeBundle(t, bWorker, usernsCfg, map[string]string{"base.txt": "w"})
	hw := respW.GetAdjust().GetHooks().GetCreateContainer()[0]
	resW := runInMountNS(t, mountNSHelperSpec{
		BundleDir: bWorker, RootfsPath: rWorker,
		HookPath: hw.GetPath(), HookArgs: hw.GetArgs(), HookEnv: hw.GetEnv(),
		InitialShmSize: "4m",
		WriteFiles:     map[string]string{"who.txt": "worker"},
		StatFSPaths:    []string{"dev/shm"},
	})
	if resW.HookExitCode != 0 || resW.ActionErr != "" {
		t.Fatalf("worker hook failed: exit=%d stderr=%q action=%q", resW.HookExitCode, resW.HookStderr, resW.ActionErr)
	}
	if resW.StatFS["dev/shm"].Bytes != 16<<20 {
		t.Fatalf("worker /dev/shm = %d, want %d (50%% of 32Mi)", resW.StatFS["dev/shm"].Bytes, 16<<20)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(rootDisk, "containers/worker", overlay.UpperDir), &st); err != nil {
		t.Fatalf("stat worker upper: %v", err)
	}
	if st.Uid != 100000 || st.Gid != 200000 {
		t.Fatalf("worker upper owner = %d:%d, want 100000:200000", st.Uid, st.Gid)
	}

	bSidecar := filepath.Join(work, "bundle-sidecar")
	rSidecar := writeBundle(t, bSidecar, "", map[string]string{"base.txt": "s"})
	hs := respS.GetAdjust().GetHooks().GetCreateContainer()[0]
	resS := runInMountNS(t, mountNSHelperSpec{
		BundleDir: bSidecar, RootfsPath: rSidecar,
		HookPath: hs.GetPath(), HookArgs: hs.GetArgs(), HookEnv: hs.GetEnv(),
		WriteFiles: map[string]string{"who.txt": "sidecar"},
	})
	if resS.HookExitCode != 0 || resS.ActionErr != "" {
		t.Fatalf("sidecar hook failed: exit=%d stderr=%q action=%q", resS.HookExitCode, resS.HookStderr, resS.ActionErr)
	}

	// Resetting worker subdir must leave sidecar subdir completely untouched.
	bReset := filepath.Join(work, "bundle-worker-reset")
	rReset := writeBundle(t, bReset, usernsCfg, map[string]string{"base.txt": "w"})
	resR := runInMountNS(t, mountNSHelperSpec{
		BundleDir: bReset, RootfsPath: rReset,
		HookPath: hookPath,
		HookArgs: []string{hookPath, "--oci-hook", "--rootdisk=" + rootDisk, "--subdir=containers/worker", "--image=ubuntu:24.04", "--digest=" + dig, "--reset"},
		HookEnv:  []string{overlay.HookEnvPath},
	})
	if resR.HookExitCode != 0 {
		t.Fatalf("worker reset failed: %s", resR.HookStderr)
	}
	if _, err := os.Stat(filepath.Join(rootDisk, "containers/worker", overlay.UpperDir, "who.txt")); !os.IsNotExist(err) {
		t.Fatalf("worker who.txt survived reset: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(rootDisk, "containers/sidecar", overlay.UpperDir, "who.txt")); err != nil || string(b) != "sidecar" {
		t.Fatalf("sidecar file affected by worker reset: %q err=%v", string(b), err)
	}

	dp.StopGracefully(syscall.SIGTERM)
}

func TestE2E_Linux_SecurityHardeningAndIsolation(t *testing.T) {
	requireLinuxRoot(t)

	// 1. ONRI-02: Host mount propagation isolation when bundle sits on MS_SHARED mount.
	t.Run("ONRI-02 MS_SHARED bundle mount never leaks stage or overlay to host mountinfo", func(t *testing.T) {
		sharedBase := filepath.Join(t.TempDir(), "shared-parent")
		mountTmpfsDir(t, sharedBase, "size=32m")
		if err := unix.Mount("", sharedBase, "", unix.MS_SHARED, ""); err != nil {
			t.Fatalf("make sharedBase MS_SHARED: %v", err)
		}
		rootDisk := filepath.Join(t.TempDir(), "rootdisk")
		mountTmpfsDir(t, rootDisk, "size=32m")

		bundle := filepath.Join(sharedBase, "bundle-shared")
		rootfs := writeBundle(t, bundle, "", map[string]string{"hello.txt": "world"})
		// Just like containerd on the host, bundle/rootfs is already a mountpoint
		// before the container mount namespace is entered and the OCI hook runs.
		if err := unix.Mount(rootfs, rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			t.Fatalf("bind mount host rootfs: %v", err)
		}
		t.Cleanup(func() { _ = unix.Unmount(rootfs, unix.MNT_DETACH) })

		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir:      bundle,
			RootfsPath:     rootfs,
			SkipSlaveRoot:  true, // Keep MS_SHARED inherited from parent!
			SkipBindRootfs: true,
			HookPath:       e2eBinPath,
			HookArgs:       []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:aaaa"},
			HookEnv:        []string{overlay.HookEnvPath},
			ReadFiles:      []string{"hello.txt"},
		})
		if res.HookExitCode != 0 || res.Files["hello.txt"] != "world" {
			t.Fatalf("MS_SHARED hook failed: exit=%d files=%v stderr=%q", res.HookExitCode, res.Files, res.HookStderr)
		}
		// Check PARENT (host) /proc/self/mountinfo: zero leaked .overlay-nri-stage or overlay mounts!
		hostMI, err := os.ReadFile("/proc/self/mountinfo")
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(string(hostMI), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 5 {
				continue
			}
			target := fields[4]
			if strings.Contains(target, ".overlay-nri-stage") || (strings.HasPrefix(target, bundle) && strings.Contains(line, " - overlay ")) {
				t.Fatalf("host mountinfo leaked container mount: %s", line)
			}
		}
		if _, err := os.Lstat(filepath.Join(bundle, ".overlay-nri-stage")); !os.IsNotExist(err) {
			t.Fatalf("orphan .overlay-nri-stage dir remained in shared bundle: %v", err)
		}
	})

	// 2. ONRI-03: statx mountpoint enforcement, admin intermediate symlink support, final symlink rejection.
	t.Run("ONRI-03 mountpoint enforcement and symlink rules", func(t *testing.T) {
		work := filepath.Join(t.TempDir(), "work")
		mountTmpfsDir(t, work, "size=32m")
		realDisk := filepath.Join(work, "data", "kubelet", "pods", "u1", "volumes", "kubernetes.io~csi", "pvc", "mount")
		mountTmpfsDir(t, realDisk, "size=16m")

		// Intermediate admin symlink (/kubelet-link -> /data/kubelet) succeeds.
		adminLink := filepath.Join(work, "kubelet-link")
		if err := os.Symlink(filepath.Join(work, "data", "kubelet"), adminLink); err != nil {
			t.Fatal(err)
		}
		viaLink := filepath.Join(adminLink, "pods", "u1", "volumes", "kubernetes.io~csi", "pvc", "mount")
		b1 := filepath.Join(work, "b1")
		r1 := writeBundle(t, b1, "", map[string]string{"a": "1"})
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir: b1, RootfsPath: r1,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + viaLink, "--image=alpine:3.21", "--digest=sha256:1111"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("intermediate admin symlink rejected: %s", res.HookStderr)
		}

		// Final-component symlink rejected.
		finalLink := filepath.Join(work, "final-symlink")
		if err := os.Symlink(realDisk, finalLink); err != nil {
			t.Fatal(err)
		}
		b2 := filepath.Join(work, "b2")
		r2 := writeBundle(t, b2, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: b2, RootfsPath: r2,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + finalLink, "--image=alpine:3.21", "--digest=sha256:1111"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 {
			t.Fatal("final-component symlink rootdisk accepted")
		}

		// Plain non-mountpoint subdir inside separate filesystem rejected without --allow-emptydir, accepted with it.
		plainSub := filepath.Join(realDisk, "non-mountpoint-emptydir")
		if err := os.MkdirAll(plainSub, 0o755); err != nil {
			t.Fatal(err)
		}
		b3 := filepath.Join(work, "b3")
		r3 := writeBundle(t, b3, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: b3, RootfsPath: r3,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + plainSub, "--image=alpine:3.21", "--digest=sha256:1111"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "non-mountpoint") {
			t.Fatalf("non-mountpoint subdir without --allow-emptydir = (exit=%d stderr=%q)", res.HookExitCode, res.HookStderr)
		}

		b4 := filepath.Join(work, "b4")
		r4 := writeBundle(t, b4, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: b4, RootfsPath: r4,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + plainSub, "--allow-emptydir", "--image=alpine:3.21", "--digest=sha256:1111"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("non-mountpoint subdir with --allow-emptydir failed: %s", res.HookStderr)
		}

		// Directory on host root filesystem ('/') rejected when --allow-emptydir=false.
		hostRootDir, err := os.MkdirTemp("/var/tmp", "overlay-nri-e2e-hostroot-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(hostRootDir) })
		var hostSt, rootSt unix.Stat_t
		if unix.Stat(hostRootDir, &hostSt) == nil && unix.Stat("/", &rootSt) == nil && hostSt.Dev == rootSt.Dev {
			b5 := filepath.Join(work, "b5")
			r5 := writeBundle(t, b5, "", map[string]string{"a": "1"})
			res = runInMountNS(t, mountNSHelperSpec{
				BundleDir: b5, RootfsPath: r5,
				HookPath: e2eBinPath,
				HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + hostRootDir, "--image=alpine:3.21", "--digest=sha256:1111"},
				HookEnv:  []string{overlay.HookEnvPath},
			})
			if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "host root filesystem") {
				t.Fatalf("host root filesystem rootdisk without --allow-emptydir = (exit=%d stderr=%q)", res.HookExitCode, res.HookStderr)
			}
		}
	})

	// 3. ONRI-01 / ONRI-04 / ONRI-05: FIFO at base-image.json doesn't hang, empty incoming digest fails closed,
	// malicious upper/ symlink to /etc/shadow replaced safely.
	t.Run("ONRI-01 ONRI-04 ONRI-05 FIFO non-blocking, fail-closed empty digest, and upper symlink defense", func(t *testing.T) {
		work := filepath.Join(t.TempDir(), "work")
		mountTmpfsDir(t, work, "size=32m")
		rootDisk := filepath.Join(work, "rootdisk")
		mountTmpfsDir(t, rootDisk, "size=16m")

		// Plant FIFO at .meta/base-image.json -> must fail fast (not hang!).
		metaDir := filepath.Join(rootDisk, overlay.MetaDir)
		if err := os.MkdirAll(metaDir, 0o700); err != nil {
			t.Fatal(err)
		}
		fifoPath := filepath.Join(metaDir, overlay.BaseImageFile)
		if err := unix.Mkfifo(fifoPath, 0o600); err != nil {
			t.Fatal(err)
		}
		bFifo := filepath.Join(work, "b-fifo")
		rFifo := writeBundle(t, bFifo, "", map[string]string{"a": "1"})
		start := time.Now()
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir: bFifo, RootfsPath: rFifo,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:1111"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 || time.Since(start) > 5*time.Second {
			t.Fatalf("FIFO base-image.json expected fast failure, got exit=%d elapsed=%s stderr=%q", res.HookExitCode, time.Since(start), res.HookStderr)
		}
		_ = os.Remove(fifoPath)

		// Pin rootDisk with non-empty upper/, then test empty incoming digest -> fail closed!
		bPin := filepath.Join(work, "b-pin")
		rPin := writeBundle(t, bPin, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bPin, RootfsPath: rPin,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:aaaa"},
			HookEnv:  []string{overlay.HookEnvPath},
			WriteFiles: map[string]string{"data.txt": "pinned"},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("pin mount failed: %s", res.HookStderr)
		}
		bEmptyDig := filepath.Join(work, "b-emptydig")
		rEmptyDig := writeBundle(t, bEmptyDig, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bEmptyDig, RootfsPath: rEmptyDig,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 || !strings.Contains(res.HookStderr, "digest missing") {
			t.Fatalf("expected fail-closed missing digest error, got exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
		}

		// Plant malicious symlink in upper/etc/hosts -> /etc/shadow, verify /etc/hosts mount replaces it without touching host.
		if err := os.MkdirAll(filepath.Join(rootDisk, overlay.UpperDir, "etc"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc/shadow", filepath.Join(rootDisk, overlay.UpperDir, "etc/hosts")); err != nil {
			t.Fatal(err)
		}
		hostsSrc := filepath.Join(work, "safe-hosts")
		if err := os.WriteFile(hostsSrc, []byte("127.0.0.1 safe\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		bSym := filepath.Join(work, "b-sym")
		rSym := writeBundle(t, bSym, "", map[string]string{"a": "1"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bSym, RootfsPath: rSym,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:aaaa"},
			HookEnv:  []string{overlay.HookEnvPath},
			ExtraMounts: []helperMount{
				{Destination: "/etc/hosts", Source: hostsSrc, Type: "bind", IsFile: true},
			},
			ReadFiles: []string{"etc/hosts"},
		})
		if res.HookExitCode != 0 || res.Files["etc/hosts"] != "127.0.0.1 safe\n" {
			t.Fatalf("symlink defense failed: exit=%d files=%v stderr=%q", res.HookExitCode, res.Files, res.HookStderr)
		}
	})
}

func TestE2E_Linux_ConcurrentHooksCrashRecoveryAndFaultCleanup(t *testing.T) {
	requireLinuxRoot(t)

	work := filepath.Join(t.TempDir(), "work")
	mountTmpfsDir(t, work, "size=64m")
	if err := unix.Mount("", work, "", unix.MS_PRIVATE, ""); err != nil {
		t.Fatal(err)
	}

	// 1. Concurrent --oci-hook invocations on the same rootdisk serialize cleanly via .meta flock.
	t.Run("concurrent hooks serialize cleanly with zero corruption or orphans", func(t *testing.T) {
		rootDisk := filepath.Join(work, "rd-concurrent")
		mountTmpfsDir(t, rootDisk, "size=16m")

		const workers = 6
		var wg sync.WaitGroup
		errs := make(chan error, workers)
		startGate := make(chan struct{})
		for i := range workers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				bdir := filepath.Join(work, fmt.Sprintf("bundle-conc-%d", idx))
				rfs := writeBundle(t, bdir, "", map[string]string{"base.txt": "ok"})
				<-startGate
				res := runInMountNS(t, mountNSHelperSpec{
					BundleDir: bdir, RootfsPath: rfs,
					HookPath: e2eBinPath,
					HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:9999"},
					HookEnv:  []string{overlay.HookEnvPath},
					ReadFiles: []string{"base.txt"},
				})
				if res.HookExitCode != 0 || res.Files["base.txt"] != "ok" {
					errs <- fmt.Errorf("worker %d failed: exit=%d stderr=%q", idx, res.HookExitCode, res.HookStderr)
					return
				}
				if _, err := os.Lstat(filepath.Join(bdir, ".overlay-nri-stage")); !os.IsNotExist(err) {
					errs <- fmt.Errorf("worker %d left orphan stage dir", idx)
				}
			}(i)
		}
		close(startGate)
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}

		// Verify base-image.json is intact and no .tmp files remain in .meta/.
		code, out, errOut := runCLI(t, e2eBinPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect after concurrent hooks failed: %s", errOut)
		}
		var rep overlay.InspectReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil || !rep.MetaPresent || rep.Meta.ImageDigest != "sha256:9999" {
			t.Fatalf("unexpected meta after concurrent hooks: err=%v rep=%+v", err, rep)
		}
		assertNoMatchingEntries(t, filepath.Join(rootDisk, overlay.MetaDir), func(name string) bool {
			return strings.HasSuffix(name, ".tmp")
		})
	})

	// 2. Budget-limited reset + crash leftovers (.reset-trash-* with 0000 locked dirs, stale meta .tmp)
	// are completely swept on subsequent mount without affecting external symlink targets.
	t.Run("budget-limited reset and crash trash recovery", func(t *testing.T) {
		rootDisk := filepath.Join(work, "rd-trash")
		mountTmpfsDir(t, rootDisk, "size=32m")

		bInit := filepath.Join(work, "b-trash-init")
		rInit := writeBundle(t, bInit, "", map[string]string{"base.txt": "ok"})
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir: bInit, RootfsPath: rInit,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=ubuntu:24.04", "--digest=sha256:aaa1"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("init mount failed: %s", res.HookStderr)
		}

		// Populate upper/ with 3000 files + 0000 locked dirs + symlink to /etc + planted stale crash artifacts.
		upper := filepath.Join(rootDisk, overlay.UpperDir)
		for i := range 3000 {
			if err := os.WriteFile(filepath.Join(upper, fmt.Sprintf("f%05d", i)), nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}
		lockedDir := filepath.Join(upper, "locked", "nested")
		if err := os.MkdirAll(lockedDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(lockedDir, "secret"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("/etc", filepath.Join(upper, "etc-link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(lockedDir, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(upper, "locked"), 0); err != nil {
			t.Fatal(err)
		}

		// Plant stale crashed writer tmp file & orphan reset-trash from a killed process.
		staleTmp := filepath.Join(rootDisk, overlay.MetaDir, ".base-image.json.99999.1.tmp")
		if err := os.WriteFile(staleTmp, []byte("truncated"), 0o600); err != nil {
			t.Fatal(err)
		}
		staleTrash := filepath.Join(rootDisk, ".reset-trash-99999.1.upper", "locked-old")
		if err := os.MkdirAll(staleTrash, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staleTrash, "old.txt"), []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(staleTrash, 0); err != nil {
			t.Fatal(err)
		}

		// Reset with tiny cleanup budget (1ns): O(1) rename succeeds immediately, container starts with clean upper/,
		// stale meta tmp is swept, and remaining trash is reported by --inspect.
		bBudget := filepath.Join(work, "b-trash-budget")
		rBudget := writeBundle(t, bBudget, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bBudget, RootfsPath: rBudget,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=ubuntu:24.04", "--digest=sha256:bbb2", "--reset", "--cleanup-budget=1ns"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("budgeted reset failed: %s", res.HookStderr)
		}
		if _, err := os.Lstat(staleTmp); !os.IsNotExist(err) {
			t.Fatalf("stale meta tmp not swept: %v", err)
		}
		code, out, _ := runCLI(t, e2eBinPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect failed: %d", code)
		}
		var rep overlay.InspectReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.UpperFiles != 0 || rep.ResetTrash == 0 || rep.Meta.RebaseCount != 1 {
			t.Fatalf("expected empty upper + pending trash after 1ns budget, got %+v meta=%+v", rep, rep.Meta)
		}

		// Subsequent normal start sweeps ALL pending trash cleanly.
		bSweep := filepath.Join(work, "b-trash-sweep")
		rSweep := writeBundle(t, bSweep, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bSweep, RootfsPath: rSweep,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=ubuntu:24.04", "--digest=sha256:bbb2", "--cleanup-budget=0s"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("sweep mount failed: %s", res.HookStderr)
		}
		code, out, _ = runCLI(t, e2eBinPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect after sweep failed: %d", code)
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.ResetTrash != 0 {
			t.Fatalf("expected 0 resetTrash after full sweep, got %+v", rep)
		}
		assertNoMatchingEntries(t, rootDisk, func(name string) bool {
			return strings.HasPrefix(name, ".reset-trash-")
		})
		// Symlink target (/etc) must never be affected.
		if _, err := os.Stat("/etc/hosts"); err != nil && !os.IsNotExist(err) {
			t.Fatalf("host /etc affected by trash sweep: %v", err)
		}
	})

	// 3. Hook failures at every stage leave zero orphan .overlay-nri-stage and preserve existing upper/ data.
	t.Run("hook failure preserves upper data and leaves zero orphan stage dirs or locks", func(t *testing.T) {
		rootDisk := filepath.Join(work, "rd-failclean")
		mountTmpfsDir(t, rootDisk, "size=16m")

		bOk := filepath.Join(work, "b-fc-ok")
		rOk := writeBundle(t, bOk, "", map[string]string{"base.txt": "ok"})
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir: bOk, RootfsPath: rOk,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:1234"},
			HookEnv:  []string{overlay.HookEnvPath},
			WriteFiles: map[string]string{"precious.txt": "must-survive"},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("initial mount failed: %s", res.HookStderr)
		}

		// Bad lowerdir (and duplicate lowerdir alias via bind mount) combined with --reset
		// MUST fail BEFORE PrepareRootDisk resets upper/!
		bBadLower := filepath.Join(work, "b-fc-badlower")
		rBadLower := writeBundle(t, bBadLower, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bBadLower, RootfsPath: rBadLower,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--lower-dir=/etc", "--reset", "--image=alpine:3.21", "--digest=sha256:5678"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 {
			t.Fatal("expected bad lowerdir /etc to fail")
		}
		dupLowerA := filepath.Join(work, "dup-lower-a")
		dupLowerB := filepath.Join(work, "dup-lower-b")
		if err := os.MkdirAll(dupLowerA, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(dupLowerB, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mount(dupLowerA, dupLowerB, "", unix.MS_BIND, ""); err != nil {
			t.Fatalf("bind dupLowerB: %v", err)
		}
		t.Cleanup(func() { _ = unix.Unmount(dupLowerB, unix.MNT_DETACH) })
		bDupLower := filepath.Join(work, "b-fc-duplower")
		rDupLower := writeBundle(t, bDupLower, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bDupLower, RootfsPath: rDupLower,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--lower-dir=" + dupLowerA, "--lower-dir=" + dupLowerB, "--reset", "--image=alpine:3.21", "--digest=sha256:5678"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 {
			t.Fatal("expected bind-alias duplicate lowerdir to fail")
		}
		if b, err := os.ReadFile(filepath.Join(rootDisk, overlay.UpperDir, "precious.txt")); err != nil || string(b) != "must-survive" {
			t.Fatalf("bad lowerdir with --reset destroyed precious data! got %q err=%v", string(b), err)
		}

		// Invalid OCI state JSON on stdin.
		bBadStdin := filepath.Join(work, "b-fc-badstdin")
		rBadStdin := writeBundle(t, bBadStdin, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bBadStdin, RootfsPath: rBadStdin,
			HookStdin: `{not-json`,
			HookPath:  e2eBinPath,
			HookArgs:  []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:1234"},
			HookEnv:   []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 {
			t.Fatal("expected invalid stdin JSON to fail")
		}

		// Missing rootfs mountpoint (SkipBindRootfs=true so rootfs isn't in mountinfo) fails cleanly without leaving .overlay-nri-stage.
		bNoMount := filepath.Join(work, "b-fc-nomount")
		rNoMount := writeBundle(t, bNoMount, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bNoMount, RootfsPath: rNoMount,
			SkipBindRootfs: true,
			HookPath:       e2eBinPath,
			HookArgs:       []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:1234"},
			HookEnv:        []string{overlay.HookEnvPath},
		})
		if res.HookExitCode == 0 {
			t.Fatal("expected non-mountpoint rootfs to fail")
		}

		for _, bd := range []string{bBadLower, bBadStdin, bNoMount} {
			if _, err := os.Lstat(filepath.Join(bd, ".overlay-nri-stage")); !os.IsNotExist(err) {
				t.Fatalf("orphan .overlay-nri-stage left in %s", bd)
			}
		}

		// Verify .meta flock was cleanly released and next healthy launch succeeds immediately and still sees precious.txt.
		bAfter := filepath.Join(work, "b-fc-after")
		rAfter := writeBundle(t, bAfter, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bAfter, RootfsPath: rAfter,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:1234"},
			HookEnv:  []string{overlay.HookEnvPath},
			ReadFiles: []string{"precious.txt"},
		})
		if res.HookExitCode != 0 || res.Files["precious.txt"] != "must-survive" {
			t.Fatalf("healthy launch after failures failed: exit=%d files=%v stderr=%q", res.HookExitCode, res.Files, res.HookStderr)
		}
	})

	// 4. Mid-lock SIGKILL crash recovery: a killed hook holding .meta flock drops the lock
	// immediately at kernel level, unblocking a waiting hook which sweeps crash leftovers.
	t.Run("SIGKILL on lock-holding hook unblocks waiter and cleans crash artifacts", func(t *testing.T) {
		rootDisk := filepath.Join(work, "rd-sigkill-hook")
		mountTmpfsDir(t, rootDisk, "size=16m")
		metaDir := filepath.Join(rootDisk, overlay.MetaDir)
		if err := os.MkdirAll(metaDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// Plant crash artifacts as if the doomed hook died mid-reset.
		staleTmp := filepath.Join(metaDir, ".base-image.json.77777.1.tmp")
		staleTrash := filepath.Join(rootDisk, ".reset-trash-77777.1.upper")
		if err := os.WriteFile(staleTmp, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(staleTrash, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(staleTrash, "junk"), []byte("j"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Spawn helper subprocess holding exclusive flock on .meta/.
		holder := exec.Command(os.Args[0])
		holder.Env = append(os.Environ(), holdLockDirEnv+"="+metaDir)
		holderOut, err := holder.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := holder.Start(); err != nil {
			t.Fatalf("start lock holder: %v", err)
		}
		t.Cleanup(func() {
			if holder.Process != nil {
				_ = holder.Process.Kill()
				_, _ = holder.Process.Wait()
			}
		})
		buf := make([]byte, 32)
		n, err := holderOut.Read(buf)
		if err != nil || !strings.Contains(string(buf[:n]), "LOCKED") {
			t.Fatalf("lock holder did not acquire lock: n=%d out=%q err=%v", n, string(buf[:n]), err)
		}

		// Start waiting --oci-hook in background; it must block while lock is held.
		bWait := filepath.Join(work, "b-sigkill-wait")
		rWait := writeBundle(t, bWait, "", map[string]string{"base.txt": "ok"})
		resCh := make(chan mountNSHelperResult, 1)
		go func() {
			resCh <- runInMountNS(t, mountNSHelperSpec{
				BundleDir: bWait, RootfsPath: rWait,
				HookPath: e2eBinPath,
				HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:7777"},
				HookEnv:  []string{overlay.HookEnvPath},
				ReadFiles: []string{"base.txt"},
			})
		}()

		select {
		case r := <-resCh:
			t.Fatalf("hook bypassed exclusive .meta flock! res=%+v", r)
		case <-time.After(250 * time.Millisecond):
		}

		// SIGKILL the lock holder -> kernel immediately releases flock -> waiting hook completes & sweeps leftovers!
		if err := holder.Process.Kill(); err != nil {
			t.Fatalf("kill lock holder: %v", err)
		}
		_ = holder.Wait()

		select {
		case res := <-resCh:
			if res.HookExitCode != 0 || res.Files["base.txt"] != "ok" {
				t.Fatalf("waiting hook failed after lock holder SIGKILL: exit=%d stderr=%q", res.HookExitCode, res.HookStderr)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("waiting hook remained stuck after lock holder SIGKILL")
		}
		if _, err := os.Lstat(staleTmp); !os.IsNotExist(err) {
			t.Fatalf("stale meta tmp remained after recovery: %v", err)
		}
		if _, err := os.Lstat(staleTrash); !os.IsNotExist(err) {
			t.Fatalf("stale reset-trash remained after recovery: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(bWait, ".overlay-nri-stage")); !os.IsNotExist(err) {
			t.Fatalf("orphan .overlay-nri-stage remained: %v", err)
		}
	})

	// 5. Deep directory tree (> fdWindow=32) inspected via --inspect CLI (incl. user.overlay.* xattrs)
	// and completely wiped via --oci-hook --reset without FD exhaustion.
	t.Run("deep tree exceeding fdWindow inspected and reset cleanly via CLI", func(t *testing.T) {
		rootDisk := filepath.Join(work, "rd-deep")
		mountTmpfsDir(t, rootDisk, "size=32m")

		bInit := filepath.Join(work, "b-deep-init")
		rInit := writeBundle(t, bInit, "", map[string]string{"base.txt": "ok"})
		res := runInMountNS(t, mountNSHelperSpec{
			BundleDir: bInit, RootfsPath: rInit,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:d1"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("deep init failed: %s", res.HookStderr)
		}

		// Create depth-80 nested directory tree (more than 2x fdWindow=32) with files and user.overlay.opaque xattr.
		const depth = 80
		cur := filepath.Join(rootDisk, overlay.UpperDir)
		for i := range depth {
			cur = filepath.Join(cur, "d")
			if err := os.Mkdir(cur, 0o755); err != nil {
				t.Fatalf("mkdir level %d: %v", i, err)
			}
			if err := os.WriteFile(filepath.Join(cur, "leaf.txt"), []byte("12345"), 0o644); err != nil {
				t.Fatalf("write level %d: %v", i, err)
			}
		}
		if err := unix.Setxattr(cur, "user.overlay.opaque", []byte("y"), 0); err != nil {
			t.Fatalf("setxattr user.overlay.opaque: %v", err)
		}

		// Verify --inspect CLI walks all 80 levels accurately without FD exhaustion.
		code, out, errOut := runCLI(t, e2eBinPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect deep tree failed (%d): %s", code, errOut)
		}
		var rep overlay.InspectReport
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatalf("decode deep inspect: %v", err)
		}
		if rep.UpperDirs != depth || rep.UpperFiles != depth || rep.UpperBytes != depth*5 || rep.UserOverlayXattrs != 1 {
			t.Fatalf("unexpected deep inspect report: %+v", rep)
		}

		// Reset via real --oci-hook binary wipes all 80 levels with zero leftover trash.
		bReset := filepath.Join(work, "b-deep-reset")
		rReset := writeBundle(t, bReset, "", map[string]string{"base.txt": "ok"})
		res = runInMountNS(t, mountNSHelperSpec{
			BundleDir: bReset, RootfsPath: rReset,
			HookPath: e2eBinPath,
			HookArgs: []string{e2eBinPath, "--oci-hook", "--rootdisk=" + rootDisk, "--image=alpine:3.21", "--digest=sha256:d2", "--reset", "--cleanup-budget=0s"},
			HookEnv:  []string{overlay.HookEnvPath},
		})
		if res.HookExitCode != 0 {
			t.Fatalf("deep reset failed: %s", res.HookStderr)
		}
		code, out, _ = runCLI(t, e2eBinPath, nil, "--inspect", "--rootdisk="+rootDisk)
		if code != 0 {
			t.Fatalf("--inspect after deep reset failed: %d", code)
		}
		if err := json.Unmarshal([]byte(out), &rep); err != nil {
			t.Fatal(err)
		}
		if rep.UpperDirs != 0 || rep.UpperFiles != 0 || rep.ResetTrash != 0 {
			t.Fatalf("expected completely clean rootdisk after deep reset, got %+v", rep)
		}
	})
}
