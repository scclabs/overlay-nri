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
	"encoding/json"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"

	"github.com/scclabs/overlay-nri/internal/overlay"
)

func TestE2E_DaemonLifecycleProbesMetricsAndShutdown(t *testing.T) {
	// Verify --version CLI contract.
	code, out, errOut := runCLI(t, e2eBinPath, nil, "--version")
	if code != 0 || strings.TrimSpace(out) != testBinaryVersion || errOut != "" {
		t.Fatalf("--version = (code=%d, stdout=%q, stderr=%q), want (0, %q, \"\")", code, out, errOut, testBinaryVersion)
	}

	for _, tc := range []struct {
		name string
		sig  os.Signal
	}{
		{"SIGTERM", syscall.SIGTERM},
		{"SIGINT", syscall.SIGINT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			hookDir := filepath.Join(workDir, "hook-bin")
			if err := os.MkdirAll(hookDir, 0o755); err != nil {
				t.Fatal(err)
			}
			// Plant stale installer temp files and an unrelated file to verify selective sweep.
			staleTmp := filepath.Join(hookDir, ".overlay-nri-99999.overlay-nri.tmp")
			keepFile := filepath.Join(hookDir, "unrelated.txt")
			if err := os.WriteFile(staleTmp, []byte("stale"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keepFile, []byte("keep"), 0o644); err != nil {
				t.Fatal(err)
			}

			hookPath := filepath.Join(hookDir, "overlay-nri")
			readyFile := filepath.Join(workDir, "overlay-nri.ready")
			liveFile := filepath.Join(workDir, "overlay-nri.live")
			metricsAddr := freeTCPAddr(t)

			nri := newNRIHarness(t, true)
			dp := startDaemon(t, daemonConfig{
				SocketPath:      nri.SocketPath(),
				HookPath:        hookPath,
				ReadyFile:       readyFile,
				LiveFile:        liveFile,
				MetricsAddr:     metricsAddr,
				LogLevel:        "debug",
				LogFormat:       "json",
				InjectStatusEnv: boolPtr(true),
				KubeletDir:      overlay.DefaultKubeletDir,
			})

			dp.WaitForAlive(10 * time.Second)
			dp.WaitForReady(10 * time.Second)

			// Verify atomic hook installation and stale temp cleanup.
			if _, err := os.Lstat(staleTmp); !os.IsNotExist(err) {
				t.Fatalf("stale tmp file not swept: err=%v", err)
			}
			if b, err := os.ReadFile(keepFile); err != nil || string(b) != "keep" {
				t.Fatalf("unrelated file altered: %q err=%v", string(b), err)
			}
			fi1, err := os.Lstat(hookPath)
			if err != nil || !fi1.Mode().IsRegular() || fi1.Mode().Perm() != 0o755 {
				t.Fatalf("hook binary stat=%v err=%v, want regular 0755", fi1, err)
			}
			srcBytes, err := os.ReadFile(e2eBinPath)
			if err != nil {
				t.Fatal(err)
			}
			dstBytes, err := os.ReadFile(hookPath)
			if err != nil || string(dstBytes) != string(srcBytes) {
				t.Fatalf("installed hook binary content mismatch (err=%v)", err)
			}

			// Verify HTTP endpoints contract.
			st, hdr, body := httpGet(t, metricsAddr, "/healthz")
			if st != "HTTP/1.1 200 OK" || body != "ok\n" || hdr["Connection"] != "close" || hdr["X-Content-Type-Options"] != "nosniff" {
				t.Fatalf("/healthz = (%q, %v, %q)", st, hdr, body)
			}
			st, _, body = httpGet(t, metricsAddr, "/readyz")
			if st != "HTTP/1.1 200 OK" || body != "ok\n" {
				t.Fatalf("/readyz = (%q, %q)", st, body)
			}
			st, hdr, body = httpDoRaw(t, metricsAddr, "HEAD /healthz HTTP/1.1\r\nHost: localhost\r\n\r\n")
			if st != "HTTP/1.1 200 OK" || body != "" || hdr["Content-Length"] != "3" {
				t.Fatalf("HEAD /healthz = (%q, %v, %q)", st, hdr, body)
			}
			st, hdr, body = httpGet(t, metricsAddr, "/metrics")
			if st != "HTTP/1.1 200 OK" || hdr["Content-Type"] != overlay.PrometheusContentType {
				t.Fatalf("/metrics = (%q, %v)", st, hdr)
			}
			if !strings.Contains(body, `overlay_nri_build_info{version="`+testBinaryVersion+`"} 1`) {
				t.Fatalf("/metrics missing build info:\n%s", body)
			}
			if got := parsePromMetricValue(t, body, "overlay_nri_connected"); got != 1 {
				t.Fatalf("overlay_nri_connected = %v, want 1", got)
			}
			if got := parsePromMetricValue(t, body, "overlay_nri_reconnects_total"); got != 0 {
				t.Fatalf("overlay_nri_reconnects_total = %v, want 0", got)
			}

			// Hook binary degradation turns /healthz, --liveness, and --health-check red, and recovers on restore.
			if err := os.Chmod(hookPath, 0o644); err != nil {
				t.Fatal(err)
			}
			if st, _, _ := httpGet(t, metricsAddr, "/healthz"); st != "HTTP/1.1 503 Service Unavailable" {
				t.Fatalf("/healthz with non-exec hook = %q, want 503", st)
			}
			if c, _, _ := runCLI(t, e2eBinPath, nil, "--liveness", "--live-file="+liveFile, "--hook-path="+hookPath); c != 1 {
				t.Fatalf("--liveness with non-exec hook = %d, want 1", c)
			}
			if err := os.Chmod(hookPath, 0o755); err != nil {
				t.Fatal(err)
			}
			if st, _, _ := httpGet(t, metricsAddr, "/healthz"); st != "HTTP/1.1 200 OK" {
				t.Fatalf("/healthz after restoring hook = %q, want 200", st)
			}

			// Verify structured JSON logging on stderr.
			foundConnected := false
			for line := range strings.SplitSeq(strings.TrimSpace(dp.Stderr()), "\n") {
				if !strings.HasPrefix(line, "{") {
					continue
				}
				var rec map[string]any
				if err := json.Unmarshal([]byte(line), &rec); err == nil {
					if rec["msg"] == "Connected to containerd NRI" {
						foundConnected = true
					}
				}
			}
			if !foundConnected {
				t.Fatalf("expected structured JSON connected log in stderr:\n%s", dp.Stderr())
			}

			// Graceful shutdown verifies exit 0 and complete resource cleanup.
			dp.StopGracefully(tc.sig)

			for _, f := range []string{readyFile, liveFile} {
				if _, err := os.Lstat(f); !os.IsNotExist(err) {
					t.Fatalf("orphan file %s remained after %v shutdown (err=%v)", f, tc.sig, err)
				}
			}
			assertNoMatchingEntries(t, hookDir, func(name string) bool {
				return strings.HasPrefix(name, ".overlay-nri-") && strings.HasSuffix(name, ".tmp")
			})
			assertNoMatchingEntries(t, workDir, func(name string) bool {
				return strings.HasSuffix(name, ".tmp")
			})

			// Both probes must fail after clean exit.
			if code, _, _ := runCLI(t, e2eBinPath, nil, "--liveness", "--live-file="+liveFile, "--hook-path="+hookPath); code != 1 {
				t.Fatalf("--liveness after shutdown = %d, want 1", code)
			}
			if code, _, _ := runCLI(t, e2eBinPath, nil, "--health-check", "--socket-path="+nri.SocketPath(), "--ready-file="+readyFile, "--hook-path="+hookPath); code != 1 {
				t.Fatalf("--health-check after shutdown = %d, want 1", code)
			}
			// HTTP listener must be closed.
			if conn, err := net.DialTimeout("tcp", metricsAddr, 300*time.Millisecond); err == nil {
				_ = conn.Close()
				t.Fatal("metrics TCP port still listening after daemon shutdown")
			}

			// Restarting the daemon against the identical installed hook binary must preserve its inode.
			dp2 := startDaemon(t, daemonConfig{
				SocketPath: nri.SocketPath(),
				HookPath:   hookPath,
				ReadyFile:  readyFile,
				LiveFile:   liveFile,
				KubeletDir: overlay.DefaultKubeletDir,
			})
			dp2.WaitForReady(10 * time.Second)
			fi2, err := os.Lstat(hookPath)
			if err != nil || !os.SameFile(fi1, fi2) {
				t.Fatalf("second daemon replaced identical hook binary (err=%v)", err)
			}
			dp2.StopGracefully(syscall.SIGTERM)
		})
	}
}

func TestE2E_NRIProtocolFullFeaturesAndContracts(t *testing.T) {
	workDir := t.TempDir()
	hookPath := filepath.Join(workDir, "overlay-nri")
	readyFile := filepath.Join(workDir, "ready")
	liveFile := filepath.Join(workDir, "live")
	metricsAddr := freeTCPAddr(t)

	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath:              nri.SocketPath(),
		HookPath:                hookPath,
		ReadyFile:               readyFile,
		LiveFile:                liveFile,
		MetricsAddr:             metricsAddr,
		HookTimeout:             "4500ms", // rounds up to 5s -> cleanup-budget clamped to 2.5s
		InjectStatusEnv:         boolPtr(true),
		AllowedNamespaces:       "team-a,team-b,kube-system",
		ExcludedNamespaces:      "kube-system",
		AllowedRootdiskPrefixes: "/var/lib/kubelet/pods/,/mnt/shared-layers/",
		KubeletDir:              overlay.DefaultKubeletDir,
		LogLevel:                "info",
		LogFormat:               "text",
	})
	dp.WaitForReady(10 * time.Second)

	ctx := t.Context()

	// 1. Passthrough: non-opted-in container (even in excluded namespace) passes through untouched.
	resp, err := nri.CreateContainer(ctx,
		&api.PodSandbox{Id: "pod-plain", Uid: "uid-plain", Namespace: "kube-system", Name: "coredns"},
		&api.Container{Id: "ctr-plain", PodSandboxId: "pod-plain", Name: "coredns"},
	)
	if err != nil {
		t.Fatalf("passthrough CreateContainer: %v", err)
	}
	if resp.GetAdjust() != nil && (len(resp.GetAdjust().GetMounts()) > 0 || len(resp.GetAdjust().GetHooks().GetCreateContainer()) > 0 || len(resp.GetAdjust().GetEnv()) > 0) {
		t.Fatalf("expected empty adjustment for passthrough, got %+v", resp.GetAdjust())
	}

	// 2. Full-feature opt-in with subdir, lower-mounts (ro allowed), ephemeral-paths + child mount requeue
	// (including /var/run/... when /run is ephemeral), reset, reset-generation, on-digest-mismatch=allow,
	// volatile, shm-size, OVERLAY_NRI_ACTIVE=1, rounded hook timeout (5s) + clamped cleanup-budget (2.5s).
	const dig1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
	podFull := &api.PodSandbox{
		Id:        "pod-full",
		Uid:       "uid-full",
		Namespace: "team-a",
		Name:      "ws-full",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "workspace":            "/mnt/.overlay-rootdisk",
			overlay.AnnotationSubDirPrefix + "workspace":           "containers/ws",
			overlay.AnnotationLowerMountsPrefix + "workspace":      "/opt/sdk,/opt/models",
			overlay.AnnotationEphemeralPathsPrefix + "workspace":   "/run,/tmp,/already",
			overlay.AnnotationResetPrefix + "workspace":            "true",
			overlay.AnnotationResetGenerationPrefix + "workspace":  "gen-42",
			overlay.AnnotationOnDigestMismatchPrefix + "workspace": "allow",
			overlay.AnnotationVolatilePrefix + "workspace":         "true",
			overlay.AnnotationShmSizePrefix + "workspace":          "256Mi",
			overlay.AnnotationBaseDigestPrefix + "workspace":       dig1, // matches runtime digest
		},
	}
	ctrFull := &api.Container{
		Id:           "ctr-full",
		PodSandboxId: podFull.Id,
		Name:         "workspace",
		Image:        &api.Image{Name: "ghcr.io/org/dev:v1@" + dig1, Digest: dig1},
		Mounts: []*api.Mount{
			{Destination: "/mnt/.overlay-rootdisk", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~csi/pvc-root/mount", Type: "bind", Options: []string{"rbind"}},
			{Destination: "/opt/sdk", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~csi/pvc-sdk/mount", Type: "bind", Options: []string{"rbind", "ro"}},
			{Destination: "/opt/models", Source: "/mnt/shared-layers/models-v1", Type: "bind", Options: []string{"rbind", "ro"}},
			{Destination: "/already", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~empty-dir/already", Type: "bind"},
			{Destination: "/var/run/secrets/kubernetes.io/serviceaccount", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~projected/sa", Type: "bind", Options: []string{"rbind", "ro"}},
			{Destination: "/run/app/sock", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~empty-dir/sock", Type: "bind", Options: []string{"rbind"}},
			{Destination: "/tmp/sub-data", Source: "/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~empty-dir/sub", Type: "bind", Options: []string{"rbind"}},
		},
	}

	resp, err = nri.CreateContainer(ctx, podFull, ctrFull)
	if err != nil {
		t.Fatalf("full-feature CreateContainer: %v", err)
	}
	adj := resp.GetAdjust()
	if adj == nil {
		t.Fatal("expected non-nil ContainerAdjustment")
	}

	// Verify exact mount adjustments returned by NRI adaptation: added/requeued
	// mounts preserve order (ephemeral tmpfs before nested child mounts) and
	// rootdisk/lower mounts are marked for pure removal.
	var addedMounts []string
	var removedMounts []string
	for _, m := range adj.GetMounts() {
		if dst, removed := m.IsMarkedForRemoval(); removed {
			removedMounts = append(removedMounts, dst)
		} else {
			addedMounts = append(addedMounts, m.GetType()+":"+m.GetDestination())
		}
	}
	slices.Sort(removedMounts)
	wantRemoved := []string{"/mnt/.overlay-rootdisk", "/opt/models", "/opt/sdk"}
	if !slices.Equal(removedMounts, wantRemoved) {
		t.Fatalf("removed mounts = %v, want %v", removedMounts, wantRemoved)
	}
	wantAdded := []string{
		"tmpfs:/run",
		"bind:/var/run/secrets/kubernetes.io/serviceaccount",
		"bind:/run/app/sock",
		"tmpfs:/tmp",
		"bind:/tmp/sub-data",
	}
	if !slices.Equal(addedMounts, wantAdded) {
		t.Fatalf("added mounts =\n  %v\nwant:\n  %v", addedMounts, wantAdded)
	}
	// Also verify the resulting container mount table after adaptation applied adjustments.
	var finalDsts []string
	for _, m := range ctrFull.GetMounts() {
		finalDsts = append(finalDsts, m.GetDestination())
	}
	wantFinal := []string{
		"/already",
		"/run",
		"/var/run/secrets/kubernetes.io/serviceaccount",
		"/run/app/sock",
		"/tmp",
		"/tmp/sub-data",
	}
	if !slices.Equal(finalDsts, wantFinal) {
		t.Fatalf("final container mount table = %v, want %v", finalDsts, wantFinal)
	}

	// Verify injected OCI CreateContainer hook contract.
	hooks := adj.GetHooks().GetCreateContainer()
	if len(hooks) != 1 {
		t.Fatalf("expected 1 hook, got %d", len(hooks))
	}
	h := hooks[0]
	if h.GetPath() != hookPath {
		t.Fatalf("hook path = %q, want %q", h.GetPath(), hookPath)
	}
	if !slices.Equal(h.GetEnv(), []string{overlay.HookEnvPath}) {
		t.Fatalf("hook env = %v, want [%q]", h.GetEnv(), overlay.HookEnvPath)
	}
	if h.GetTimeout() == nil || h.GetTimeout().GetValue() != 5 {
		t.Fatalf("hook timeout = %v, want 5", h.GetTimeout())
	}
	wantArgs := []string{
		hookPath,
		"--oci-hook",
		"--rootdisk=/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~csi/pvc-root/mount",
		"--subdir=containers/ws",
		"--lower-dir=/var/lib/kubelet/pods/uid-full/volumes/kubernetes.io~csi/pvc-sdk/mount",
		"--lower-dir=/mnt/shared-layers/models-v1",
		"--image=ghcr.io/org/dev:v1",
		"--digest=" + dig1,
		"--reset",
		"--reset-generation=gen-42",
		"--on-digest-mismatch=allow",
		"--volatile",
		"--shm-bytes=268435456",
		"--cleanup-budget=2.5s",
	}
	if !slices.Equal(h.GetArgs(), wantArgs) {
		t.Fatalf("hook args mismatch:\ngot:  %v\nwant: %v", h.GetArgs(), wantArgs)
	}
	foundStatusEnv := false
	for _, kv := range adj.GetEnv() {
		if kv.GetKey() == "OVERLAY_NRI_ACTIVE" && kv.GetValue() == "1" {
			foundStatusEnv = true
		}
	}
	if !foundStatusEnv {
		t.Fatalf("OVERLAY_NRI_ACTIVE=1 missing from env: %+v", adj.GetEnv())
	}

	// 3. CRI-O image annotations + shm-size-percent with memory limit + on-digest-mismatch=reset.
	podCRIO := &api.PodSandbox{
		Id:        "pod-crio",
		Uid:       "uid-crio",
		Namespace: "team-b",
		Name:      "crio-pod",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "app":            "/mnt/root",
			overlay.AnnotationShmSizePercentPrefix + "app":   "25",
			overlay.AnnotationOnDigestMismatchPrefix + "app": "reset",
		},
	}
	ctrCRIO := &api.Container{
		Id:           "ctr-crio",
		PodSandboxId: podCRIO.Id,
		Name:         "app",
		Annotations: map[string]string{
			"io.kubernetes.cri-o.ImageName": "quay.io/demo/app:v2",
			"io.kubernetes.cri-o.ImageRef":  "sha256:abcdef0123456789",
		},
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/uid-crio/volumes/kubernetes.io~csi/pvc-1/mount"},
		},
		Linux: &api.LinuxContainer{
			Resources: &api.LinuxResources{
				Memory: &api.LinuxMemory{Limit: api.Int64(1 << 30)}, // 1 GiB -> 25% = 256 MiB
			},
		},
	}
	resp, err = nri.CreateContainer(ctx, podCRIO, ctrCRIO)
	if err != nil {
		t.Fatalf("CRI-O CreateContainer: %v", err)
	}
	crioArgs := resp.GetAdjust().GetHooks().GetCreateContainer()[0].GetArgs()
	for _, want := range []string{
		"--image=quay.io/demo/app:v2",
		"--digest=sha256:abcdef0123456789",
		"--on-digest-mismatch=reset",
		"--shm-bytes=268435456",
	} {
		if !slices.Contains(crioArgs, want) {
			t.Fatalf("CRI-O hook args %v missing %q", crioArgs, want)
		}
	}

	// 4. Policy rejections: excluded namespace, non-allowed namespace, disallowed prefix.
	rejectCases := []struct {
		name string
		pod  *api.PodSandbox
		ctr  *api.Container
	}{
		{
			name: "excluded namespace overrides allowed",
			pod: &api.PodSandbox{
				Id: "p-exc", Uid: "u-exc", Namespace: "kube-system", Name: "exc",
				Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
			},
			ctr: &api.Container{
				Id: "c-exc", Name: "app",
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u-exc/volumes/kubernetes.io~csi/pvc/mount"}},
			},
		},
		{
			name: "namespace not in allowlist",
			pod: &api.PodSandbox{
				Id: "p-ns", Uid: "u-ns", Namespace: "default", Name: "denied-ns",
				Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
			},
			ctr: &api.Container{
				Id: "c-ns", Name: "app",
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u-ns/volumes/kubernetes.io~csi/pvc/mount"}},
			},
		},
		{
			name: "prefix boundary lookalike rejected",
			pod: &api.PodSandbox{
				Id: "p-pfx", Uid: "u-pfx", Namespace: "team-a", Name: "bad-pfx",
				Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
			},
			ctr: &api.Container{
				Id: "c-pfx", Name: "app",
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/mnt/shared-layers-evil/pvc"}},
			},
		},
	}
	for _, tc := range rejectCases {
		if _, err := nri.CreateContainer(ctx, tc.pod, tc.ctr); err == nil {
			t.Fatalf("policy case %q succeeded, want rejection", tc.name)
		}
	}

	// 5. Verify exact Prometheus counters and histogram count via real HTTP /metrics.
	_, _, metricsBody := httpGet(t, metricsAddr, "/metrics")
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="passthrough"}`); got != 1 {
		t.Fatalf("passthrough metric = %v, want 1", got)
	}
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="injected"}`); got != 2 {
		t.Fatalf("injected metric = %v, want 2", got)
	}
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="rejected"}`); got != 3 {
		t.Fatalf("rejected metric = %v, want 3", got)
	}
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_duration_seconds_count`); got != 6 {
		t.Fatalf("duration count = %v, want 6", got)
	}

	dp.StopGracefully(syscall.SIGTERM)

	// 6. Custom --annotation-prefix, --inject-status-env=false, and --allow-emptydir=true.
	t.Run("custom annotation prefix and allow-emptydir", func(t *testing.T) {
		dpCustom := startDaemon(t, daemonConfig{
			SocketPath:       nri.SocketPath(),
			HookPath:         hookPath,
			ReadyFile:        readyFile,
			LiveFile:         liveFile,
			AnnotationPrefix: "custom.example.io/",
			HookTimeout:      "0s", // disables hook timeout cleanly
			InjectStatusEnv:  boolPtr(false),
			KubeletDir:       overlay.DefaultKubeletDir,
			AllowEmptyDir:    true,
		})
		dpCustom.WaitForReady(10 * time.Second)

		// Default prefix is ignored.
		podDef := &api.PodSandbox{
			Id: "pod-def", Uid: "u-def", Namespace: "default", Name: "def",
			Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
		}
		ctrDef := &api.Container{
			Id: "ctr-def", Name: "app",
			Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u-def/volumes/kubernetes.io~empty-dir/root"}},
		}
		r, err := nri.CreateContainer(ctx, podDef, ctrDef)
		if err != nil || (r.GetAdjust() != nil && len(r.GetAdjust().GetHooks().GetCreateContainer()) > 0) {
			t.Fatalf("default prefix should be ignored under custom prefix: resp=%+v err=%v", r, err)
		}

		// Custom prefix is honored, --allow-emptydir propagated, timeout omitted, OVERLAY_NRI_ACTIVE omitted.
		podCust := &api.PodSandbox{
			Id: "pod-cust", Uid: "u-cust", Namespace: "default", Name: "cust",
			Annotations: map[string]string{
				"custom.example.io/mount.app":            "/mnt/root",
				"custom.example.io/shm-size-percent.app": "50", // no memory limit -> WARN and skip
			},
		}
		ctrCust := &api.Container{
			Id: "ctr-cust", Name: "app",
			Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u-cust/volumes/kubernetes.io~empty-dir/root"}},
		}
		r, err = nri.CreateContainer(ctx, podCust, ctrCust)
		if err != nil {
			t.Fatalf("custom prefix CreateContainer: %v", err)
		}
		custHook := r.GetAdjust().GetHooks().GetCreateContainer()[0]
		if custHook.GetTimeout() != nil {
			t.Fatalf("expected nil hook timeout when --hook-timeout=0s, got %v", custHook.GetTimeout())
		}
		args := custHook.GetArgs()
		if !slices.Contains(args, "--allow-emptydir") {
			t.Fatalf("expected --allow-emptydir in args %v", args)
		}
		if len(r.GetAdjust().GetEnv()) != 0 {
			t.Fatalf("expected no env with --inject-status-env=false, got %+v", r.GetAdjust().GetEnv())
		}
		dpCustom.StopGracefully(syscall.SIGTERM)
	})
}

func TestE2E_PodContainerStateTransitions(t *testing.T) {
	workDir := t.TempDir()
	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath: nri.SocketPath(),
		HookPath:   filepath.Join(workDir, "overlay-nri"),
		ReadyFile:  filepath.Join(workDir, "ready"),
		LiveFile:   filepath.Join(workDir, "live"),
		KubeletDir: overlay.DefaultKubeletDir,
	})
	dp.WaitForReady(10 * time.Second)

	ctx := t.Context()
	const podUID = "uid-state"
	const rootSrc = "/var/lib/kubelet/pods/" + podUID + "/volumes/kubernetes.io~csi/pvc-shared/mount"
	pod := &api.PodSandbox{
		Id:        "pod-state",
		Uid:       podUID,
		Namespace: "default",
		Name:      "lifecycle",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "bad":      "/mnt/root",
			overlay.AnnotationLowerMountsPrefix + "bad": "/opt/missing",
			overlay.AnnotationMountPrefix + "init":     "/mnt/root",
			overlay.AnnotationMountPrefix + "app":      "/mnt/root",
			overlay.AnnotationMountPrefix + "sidecar":  "/mnt/root",
			overlay.AnnotationSubDirPrefix + "sidecar": "containers/sidecar",
		},
	}

	newCtr := func(id, name string) *api.Container {
		return &api.Container{
			Id: id, PodSandboxId: pod.Id, Name: name,
			Mounts: []*api.Mount{{Destination: "/mnt/root", Source: rootSrc}},
		}
	}

	// 1. Rejected CreateContainer must NOT leak a rootdisk claim.
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-bad", "bad")); err == nil {
		t.Fatal("expected rejection for missing lower-mount")
	}

	// 2. initContainer claims (rootSrc, "").
	initCtr := newCtr("ctr-init-1", "init")
	if _, err := nri.CreateContainer(ctx, pod, initCtr); err != nil {
		t.Fatalf("init CreateContainer: %v", err)
	}

	// 3. sidecar using distinct subdir succeeds concurrently!
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-sidecar-1", "sidecar")); err != nil {
		t.Fatalf("sidecar with distinct subdir CreateContainer: %v", err)
	}

	// 4. Concurrent app competing for same (rootSrc, "") is REJECTED while init is alive.
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-app-1", "app")); err == nil {
		t.Fatal("expected concurrent claim rejection while init is running")
	}

	// 5. StopContainer(init) releases claim -> sequential handoff to app succeeds!
	if _, err := nri.StopContainer(ctx, pod, initCtr); err != nil {
		t.Fatalf("StopContainer(init): %v", err)
	}
	appCtr1 := newCtr("ctr-app-1", "app")
	if _, err := nri.CreateContainer(ctx, pod, appCtr1); err != nil {
		t.Fatalf("app CreateContainer after init stopped: %v", err)
	}

	// 6. Delayed RemoveContainer(init) must NOT release app's claim.
	if err := nri.RemoveContainer(ctx, pod, initCtr); err != nil {
		t.Fatalf("RemoveContainer(init): %v", err)
	}
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-init-2", "init")); err == nil {
		t.Fatal("delayed RemoveContainer(init) leaked app's active claim")
	}

	// 7. Same container restarting with new ID updates claim; delayed RemoveContainer(old) keeps new claim intact.
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-app-2", "app")); err != nil {
		t.Fatalf("app restart CreateContainer: %v", err)
	}
	if err := nri.RemoveContainer(ctx, pod, appCtr1); err != nil {
		t.Fatalf("RemoveContainer(app-1): %v", err)
	}
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-init-3", "init")); err == nil {
		t.Fatal("delayed RemoveContainer(app-1) evicted app-2's active claim")
	}

	// 8. RemovePodSandbox releases all remaining claims for the pod.
	if err := nri.RemovePodSandbox(ctx, pod); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if _, err := nri.CreateContainer(ctx, pod, newCtr("ctr-init-4", "init")); err != nil {
		t.Fatalf("init CreateContainer after RemovePodSandbox: %v", err)
	}

	dp.StopGracefully(syscall.SIGTERM)
}

func TestE2E_InvalidInputsAndAdversarialRequests(t *testing.T) {
	// 1. Invalid daemon CLI configurations exit 2 cleanly without leaving ready/live/hook artifacts.
	cliDir := t.TempDir()
	hookPath := filepath.Join(cliDir, "hook")
	readyFile := filepath.Join(cliDir, "ready")
	liveFile := filepath.Join(cliDir, "live")
	badDaemonInvocations := [][]string{
		{"--socket-path=relative.sock", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--ready-file=" + readyFile, "--live-file=" + readyFile, "--hook-path=" + hookPath},
		{"--plugin-idx=9", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--annotation-prefix=BadPrefix", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--metrics-addr=127.0.0.1:99999", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--log-level=verbose", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--hook-timeout=-1s", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--allowed-namespaces=a,,b", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--allowed-rootdisk-prefixes=/var/../etc", "--hook-path=" + hookPath, "--ready-file=" + readyFile, "--live-file=" + liveFile},
		{"--version", "unexpected-arg"},
	}
	for _, args := range badDaemonInvocations {
		code, _, errOut := runCLI(t, e2eBinPath, nil, args...)
		if code != 2 || strings.TrimSpace(errOut) == "" {
			t.Fatalf("bad CLI %v = (code=%d, stderr=%q), want exit 2 with error", args, code, errOut)
		}
	}
	for _, f := range []string{hookPath, readyFile, liveFile} {
		if _, err := os.Lstat(f); !os.IsNotExist(err) {
			t.Fatalf("invalid CLI invocation created artifact %s", f)
		}
	}

	// 2. Invalid --inspect and --oci-hook CLI invocations.
	for _, tc := range []struct {
		args []string
		want int
	}{
		{[]string{"--inspect"}, 2},
		{[]string{"--inspect", "--rootdisk=/tmp/rd", "--subdir=../escape"}, 2},
		{[]string{"--inspect", "--rootdisk=/tmp/does-not-exist-overlay-nri-e2e"}, 1},
		{[]string{"--oci-hook", "--cleanup-budget=-5ms"}, 2},
		{[]string{"--oci-hook", "--lower-dir="}, 2},
	} {
		code, _, _ := runCLI(t, e2eBinPath, strings.NewReader("{}"), tc.args...)
		if code != tc.want {
			t.Fatalf("CLI %v = exit %d, want %d", tc.args, code, tc.want)
		}
	}

	// 3. Adversarial NRI requests over real ttrpc socket.
	workDir := t.TempDir()
	metricsAddr := freeTCPAddr(t)
	nri := newNRIHarness(t, true)
	dp := startDaemon(t, daemonConfig{
		SocketPath:  nri.SocketPath(),
		HookPath:    filepath.Join(workDir, "overlay-nri"),
		ReadyFile:   filepath.Join(workDir, "ready"),
		LiveFile:    filepath.Join(workDir, "live"),
		MetricsAddr: metricsAddr,
		KubeletDir:  overlay.DefaultKubeletDir,
	})
	dp.WaitForReady(10 * time.Second)

	const uid = "uid-adv"
	const validSrc = "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-1/mount"
	const digA = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const digB = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	adversarialCases := []struct {
		name string
		pod  *api.PodSandbox
		ctr  *api.Container
	}{
		{
			name: "reserved mount path /dev/shm",
			pod:  &api.PodSandbox{Id: "p1", Uid: uid, Namespace: "default", Name: "p1", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/dev/shm"}},
			ctr:  &api.Container{Id: "c1", Name: "app", Mounts: []*api.Mount{{Destination: "/dev/shm", Source: validSrc}}},
		},
		{
			name: "missing pod UID under kubelet confinement",
			pod:  &api.PodSandbox{Id: "p2", Uid: "", Namespace: "default", Name: "p2", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr:  &api.Container{Id: "c2", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc}}},
		},
		{
			name: "cross-pod UID volume theft",
			pod:  &api.PodSandbox{Id: "p3", Uid: uid, Namespace: "default", Name: "p3", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr:  &api.Container{Id: "c3", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/victim-uid/volumes/kubernetes.io~csi/pvc/mount"}}},
		},
		{
			name: "read-only projected volume plugin",
			pod:  &api.PodSandbox{Id: "p4", Uid: uid, Namespace: "default", Name: "p4", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr:  &api.Container{Id: "c4", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~secret/tok"}}},
		},
		{
			name: "emptyDir rejected when AllowEmptyDir=false",
			pod:  &api.PodSandbox{Id: "p5", Uid: uid, Namespace: "default", Name: "p5", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr:  &api.Container{Id: "c5", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~empty-dir/ed"}}},
		},
		{
			name: "read-only rootdisk mount rejected",
			pod:  &api.PodSandbox{Id: "p6", Uid: uid, Namespace: "default", Name: "p6", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr:  &api.Container{Id: "c6", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc, Options: []string{"rbind", "ro"}}}},
		},
		{
			name: "duplicate rootdisk destination in same container",
			pod:  &api.PodSandbox{Id: "p7", Uid: uid, Namespace: "default", Name: "p7", Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"}},
			ctr: &api.Container{Id: "c7", Name: "app", Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: validSrc},
				{Destination: "/mnt/root", Source: validSrc},
			}},
		},
		{
			name: "mutually exclusive shm-size and shm-size-percent",
			pod: &api.PodSandbox{Id: "p8", Uid: uid, Namespace: "default", Name: "p8", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":          "/mnt/root",
				overlay.AnnotationShmSizePrefix + "app":        "64Mi",
				overlay.AnnotationShmSizePercentPrefix + "app": "50",
			}},
			ctr: &api.Container{Id: "c8", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc}}},
		},
		{
			name: "nested ephemeral paths rejected",
			pod: &api.PodSandbox{Id: "p9", Uid: uid, Namespace: "default", Name: "p9", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":          "/mnt/root",
				overlay.AnnotationEphemeralPathsPrefix + "app": "/var,/var/cache",
			}},
			ctr: &api.Container{Id: "c9", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc}}},
		},
		{
			name: "colliding ephemeral-paths and lower-mounts",
			pod: &api.PodSandbox{Id: "p10", Uid: uid, Namespace: "default", Name: "p10", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":          "/mnt/root",
				overlay.AnnotationEphemeralPathsPrefix + "app": "/opt/sdk",
				overlay.AnnotationLowerMountsPrefix + "app":    "/opt/sdk",
			}},
			ctr: &api.Container{Id: "c10", Name: "app", Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: validSrc},
				{Destination: "/opt/sdk", Source: "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/sdk/mount", Options: []string{"ro"}},
			}},
		},
		{
			name: "lower-mount source overlaps rootdisk",
			pod: &api.PodSandbox{Id: "p11", Uid: uid, Namespace: "default", Name: "p11", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":       "/mnt/root",
				overlay.AnnotationLowerMountsPrefix + "app": "/opt/sdk",
			}},
			ctr: &api.Container{Id: "c11", Name: "app", Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: validSrc},
				{Destination: "/opt/sdk", Source: validSrc + "/sub", Options: []string{"ro"}},
			}},
		},
		{
			name: "fail-closed runtime digest vs base-digest mismatch",
			pod: &api.PodSandbox{Id: "p12", Uid: uid, Namespace: "default", Name: "p12", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":      "/mnt/root",
				overlay.AnnotationBaseDigestPrefix + "app": digA,
			}},
			ctr: &api.Container{
				Id: "c12", Name: "app",
				Image:  &api.Image{Name: "ubuntu:24.04", Digest: digB},
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc}},
			},
		},
		{
			name: "control character in annotation value",
			pod: &api.PodSandbox{Id: "p13", Uid: uid, Namespace: "default", Name: "p13", Annotations: map[string]string{
				overlay.AnnotationMountPrefix + "app":  "/mnt/root",
				overlay.AnnotationSubDirPrefix + "app": "bad\n--reset",
			}},
			ctr: &api.Container{Id: "c13", Name: "app", Mounts: []*api.Mount{{Destination: "/mnt/root", Source: validSrc}}},
		},
	}

	ctx := t.Context()
	for _, tc := range adversarialCases {
		t.Run("NRI/"+tc.name, func(t *testing.T) {
			if _, err := nri.CreateContainer(ctx, tc.pod, tc.ctr); err == nil {
				t.Fatalf("expected rejection for adversarial case %q", tc.name)
			}
		})
	}

	// 4. Adversarial HTTP requests + 16-connection cap + recovery after connections close.
	if st, hdr, _ := httpDoRaw(t, metricsAddr, "POST /metrics HTTP/1.1\r\nHost: x\r\n\r\n"); st != "HTTP/1.1 405 Method Not Allowed" || hdr["Allow"] != "GET, HEAD" {
		t.Fatalf("POST /metrics = (%q, %v)", st, hdr)
	}
	if st, _, _ := httpGet(t, metricsAddr, "/does-not-exist"); st != "HTTP/1.1 404 Not Found" {
		t.Fatalf("GET /does-not-exist = %q", st)
	}
	if st, _, _ := httpDoRaw(t, metricsAddr, "NOT_HTTP\r\n\r\n"); st != "HTTP/1.1 400 Bad Request" {
		t.Fatalf("malformed HTTP = %q", st)
	}
	oversized := "GET /metrics HTTP/1.1\r\nX-Pad: " + strings.Repeat("A", 5000) + "\r\n\r\n"
	if st, _, _ := httpDoRaw(t, metricsAddr, oversized); st != "HTTP/1.1 431 Request Header Fields Too Large" {
		t.Fatalf("oversized HTTP header = %q", st)
	}

	// Saturate all 16 HTTP slots with idle connections; verify 17th is dropped promptly,
	// and once idle connections close, /healthz recovers immediately.
	var held []net.Conn
	for range 16 {
		c, err := net.DialTimeout("tcp", metricsAddr, 2*time.Second)
		if err != nil {
			t.Fatalf("dial idle conn: %v", err)
		}
		held = append(held, c)
	}
	waitUntil(t, 5*time.Second, "17th excess HTTP connection closed immediately", func() bool {
		c, err := net.DialTimeout("tcp", metricsAddr, time.Second)
		if err != nil {
			return false
		}
		defer func() { _ = c.Close() }()
		_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		_, rerr := c.Read(make([]byte, 1))
		return rerr == io.EOF
	})
	for _, c := range held {
		_ = c.Close()
	}
	waitUntil(t, 5*time.Second, "/healthz recovers after idle HTTP slots released", func() bool {
		conn, err := net.DialTimeout("tcp", metricsAddr, time.Second)
		if err != nil {
			return false
		}
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
		_, _ = io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: x\r\n\r\n")
		b, _ := io.ReadAll(conn)
		return strings.Contains(string(b), "200 OK")
	})

	dp.StopGracefully(syscall.SIGTERM)
}

func TestE2E_ConcurrencyAndLockContention(t *testing.T) {
	workDir := t.TempDir()
	hookDir := filepath.Join(workDir, "bin")
	hookPath := filepath.Join(hookDir, "overlay-nri")
	readyFile := filepath.Join(workDir, "ready")
	liveFile := filepath.Join(workDir, "live")
	metricsAddr := freeTCPAddr(t)

	nri := newNRIHarness(t, true)
	dp1 := startDaemon(t, daemonConfig{
		SocketPath:  nri.SocketPath(),
		HookPath:    hookPath,
		ReadyFile:   readyFile,
		LiveFile:    liveFile,
		MetricsAddr: metricsAddr,
		KubeletDir:  overlay.DefaultKubeletDir,
	})
	dp1.WaitForReady(10 * time.Second)

	// 1. Duplicate daemon contending for the same --live-file exits 1 without disturbing dp1.
	code, _, errOut := runCLI(t, e2eBinPath, nil,
		"--socket-path="+nri.SocketPath(),
		"--hook-path="+hookPath,
		"--ready-file="+filepath.Join(workDir, "ready2"),
		"--live-file="+liveFile,
	)
	if code != 1 || !strings.Contains(errOut, "locked by another running daemon") {
		t.Fatalf("duplicate daemon = (code=%d, stderr=%q), want exit 1 with lock error", code, errOut)
	}
	if c, _, _ := runCLI(t, e2eBinPath, nil, "--liveness", "--live-file="+liveFile, "--hook-path="+hookPath); c != 0 {
		t.Fatalf("primary daemon liveness broken by duplicate start: code=%d", c)
	}

	// 2. Concurrent hook installs serialized by directory flock leave zero .tmp files.
	raceHookDir := filepath.Join(workDir, "race-bin")
	raceHookPath := filepath.Join(raceHookDir, "overlay-nri")
	var installWG sync.WaitGroup
	for i := range 5 {
		installWG.Add(1)
		go func(idx int) {
			defer installWG.Done()
			// Start with an already-locked liveFile so each contender runs installSelf then exits cleanly.
			_, _, _ = runCLI(t, e2eBinPath, nil,
				"--socket-path="+nri.SocketPath(),
				"--hook-path="+raceHookPath,
				"--ready-file="+filepath.Join(workDir, "race-ready-"+string(rune('a'+idx))),
				"--live-file="+liveFile,
			)
		}(i)
	}
	installWG.Wait()
	if fi, err := os.Lstat(raceHookPath); err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm() != 0o755 {
		t.Fatalf("concurrent hook install produced invalid binary: stat=%v err=%v", fi, err)
	}
	assertNoMatchingEntries(t, raceHookDir, func(name string) bool {
		return strings.HasPrefix(name, ".overlay-nri-") && strings.HasSuffix(name, ".tmp")
	})

	// 3. Concurrent NRI CreateContainer burst: 8 contenders racing for the SAME (pod, rootdisk, subdir)
	// plus 8 independent opted-in pods and 8 passthrough pods.
	ctx := t.Context()
	const contestedUID = "uid-race"
	const contestedSrc = "/var/lib/kubelet/pods/" + contestedUID + "/volumes/kubernetes.io~csi/pvc-race/mount"
	contestedAnns := make(map[string]string, 8)
	for i := range 8 {
		contestedAnns[overlay.AnnotationMountPrefix+"racer-"+string(rune('a'+i))] = "/mnt/root"
	}
	contestedPod := &api.PodSandbox{
		Id:          "pod-race",
		Uid:         contestedUID,
		Namespace:   "default",
		Name:        "race",
		Annotations: contestedAnns,
	}

	var (
		wg               sync.WaitGroup
		contestedWinners atomic.Int32
		contestedRejects atomic.Int32
		indepOK          atomic.Int32
		passOK           atomic.Int32
	)
	startGate := make(chan struct{})

	for i := range 8 {
		wg.Add(3)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			name := "racer-" + string(rune('a'+idx))
			ctr := &api.Container{
				Id: "ctr-" + name, PodSandboxId: contestedPod.Id, Name: name,
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: contestedSrc}},
			}
			if _, err := nri.CreateContainer(ctx, contestedPod, ctr); err == nil {
				contestedWinners.Add(1)
			} else {
				contestedRejects.Add(1)
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			<-startGate
			uid := "uid-indep-" + string(rune('a'+idx))
			p := &api.PodSandbox{
				Id: "pod-indep-" + string(rune('a'+idx)), Uid: uid, Namespace: "default", Name: "indep",
				Annotations: map[string]string{overlay.AnnotationMountPrefix + "app": "/mnt/root"},
			}
			c := &api.Container{
				Id: "ctr-indep-" + string(rune('a'+idx)), PodSandboxId: p.Id, Name: "app",
				Mounts: []*api.Mount{{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc/mount"}},
			}
			if r, err := nri.CreateContainer(ctx, p, c); err == nil && len(r.GetAdjust().GetHooks().GetCreateContainer()) == 1 {
				indepOK.Add(1)
			}
		}(i)

		go func(idx int) {
			defer wg.Done()
			<-startGate
			p := &api.PodSandbox{Id: "pod-pass-" + string(rune('a'+idx)), Namespace: "default", Name: "pass"}
			c := &api.Container{Id: "ctr-pass-" + string(rune('a'+idx)), PodSandboxId: p.Id, Name: "app"}
			if _, err := nri.CreateContainer(ctx, p, c); err == nil {
				passOK.Add(1)
			}
		}(i)
	}
	close(startGate)
	wg.Wait()

	if contestedWinners.Load() != 1 || contestedRejects.Load() != 7 {
		t.Fatalf("contested race winners=%d rejects=%d, want 1 and 7", contestedWinners.Load(), contestedRejects.Load())
	}
	if indepOK.Load() != 8 || passOK.Load() != 8 {
		t.Fatalf("independent=%d passthrough=%d, want 8 and 8", indepOK.Load(), passOK.Load())
	}

	_, _, metricsBody := httpGet(t, metricsAddr, "/metrics")
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="injected"}`); got != 9 {
		t.Fatalf("injected = %v, want 9", got)
	}
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="rejected"}`); got != 7 {
		t.Fatalf("rejected = %v, want 7", got)
	}
	if got := parsePromMetricValue(t, metricsBody, `overlay_nri_create_container_total{result="passthrough"}`); got != 8 {
		t.Fatalf("passthrough = %v, want 8", got)
	}

	dp1.StopGracefully(syscall.SIGTERM)
}

func TestE2E_NRIDisconnectReconnectAndSynchronizeRecovery(t *testing.T) {
	workDir := t.TempDir()
	hookPath := filepath.Join(workDir, "overlay-nri")
	readyFile := filepath.Join(workDir, "ready")
	liveFile := filepath.Join(workDir, "live")
	metricsAddr := freeTCPAddr(t)

	// 1. Start daemon BEFORE the NRI socket exists (unavailable dependency).
	nri := newNRIHarness(t, false)
	dp := startDaemon(t, daemonConfig{
		SocketPath:  nri.SocketPath(),
		HookPath:    hookPath,
		ReadyFile:   readyFile,
		LiveFile:    liveFile,
		MetricsAddr: metricsAddr,
		KubeletDir:  overlay.DefaultKubeletDir,
	})

	dp.WaitForAlive(10 * time.Second)

	// Alive (/healthz=200) but not connected (/readyz=503, connected=0, --health-check=1).
	if st, _, _ := httpGet(t, metricsAddr, "/healthz"); st != "HTTP/1.1 200 OK" {
		t.Fatalf("/healthz while waiting for NRI = %q, want 200 OK", st)
	}
	if st, _, _ := httpGet(t, metricsAddr, "/readyz"); st != "HTTP/1.1 503 Service Unavailable" {
		t.Fatalf("/readyz while waiting for NRI = %q, want 503", st)
	}
	if code, _, _ := runCLI(t, e2eBinPath, nil, "--health-check", "--socket-path="+nri.SocketPath(), "--ready-file="+readyFile, "--hook-path="+hookPath); code != 1 {
		t.Fatalf("--health-check while disconnected = %d, want 1", code)
	}
	_, _, body := httpGet(t, metricsAddr, "/metrics")
	if got := parsePromMetricValue(t, body, "overlay_nri_connected"); got != 0 {
		t.Fatalf("connected before NRI up = %v, want 0", got)
	}

	// 2. Start NRI runtime -> daemon connects automatically and becomes ready.
	nri.Start()
	dp.WaitForReady(10 * time.Second)
	if st, _, _ := httpGet(t, metricsAddr, "/readyz"); st != "HTTP/1.1 200 OK" {
		t.Fatalf("/readyz after NRI start = %q, want 200", st)
	}

	// Claim two pods: podLive (will survive runtime restart) and podStale (will vanish across restart).
	ctx := t.Context()
	const liveUID = "uid-live"
	const liveSrc = "/var/lib/kubelet/pods/" + liveUID + "/volumes/kubernetes.io~csi/pvc-live/mount"
	podLive := &api.PodSandbox{
		Id: "pod-live", Uid: liveUID, Namespace: "default", Name: "live",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "c1": "/mnt/root",
			overlay.AnnotationMountPrefix + "c2": "/mnt/root",
		},
	}
	c1 := &api.Container{
		Id: "ctr-c1", PodSandboxId: podLive.Id, Name: "c1",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: liveSrc}},
	}
	respC1, err := nri.CreateContainer(ctx, podLive, c1)
	if err != nil {
		t.Fatalf("CreateContainer(c1): %v", err)
	}

	const staleUID = "uid-stale"
	const staleSrc = "/var/lib/kubelet/pods/" + staleUID + "/volumes/kubernetes.io~csi/pvc-stale/mount"
	podStale := &api.PodSandbox{
		Id: "pod-stale", Uid: staleUID, Namespace: "default", Name: "stale",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "old": "/mnt/root",
			overlay.AnnotationMountPrefix + "new": "/mnt/root",
		},
	}
	staleOld := &api.Container{
		Id: "ctr-stale-old", PodSandboxId: podStale.Id, Name: "old",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: staleSrc}},
	}
	if _, err := nri.CreateContainer(ctx, podStale, staleOld); err != nil {
		t.Fatalf("CreateContainer(staleOld): %v", err)
	}

	// 3. Simulate containerd crash/disconnect: daemon stays alive, drops readiness, increments reconnects.
	nri.Stop()
	dp.WaitForNotReady(10 * time.Second)
	if c, _, _ := runCLI(t, e2eBinPath, nil, "--liveness", "--live-file="+liveFile, "--hook-path="+hookPath); c != 0 {
		t.Fatalf("daemon must stay alive during NRI disconnect, --liveness=%d", c)
	}
	if st, _, _ := httpGet(t, metricsAddr, "/healthz"); st != "HTTP/1.1 200 OK" {
		t.Fatalf("/healthz during disconnect = %q, want 200", st)
	}
	if st, _, _ := httpGet(t, metricsAddr, "/readyz"); st != "HTTP/1.1 503 Service Unavailable" {
		t.Fatalf("/readyz during disconnect = %q, want 503", st)
	}
	waitUntil(t, 5*time.Second, "overlay_nri_reconnects_total >= 1 and connected == 0", func() bool {
		_, _, m := httpGet(t, metricsAddr, "/metrics")
		return parsePromMetricValue(t, m, "overlay_nri_connected") == 0 &&
			parsePromMetricValue(t, m, "overlay_nri_reconnects_total") >= 1
	})

	// 4. Restart NRI runtime with a post-restart snapshot:
	// - podLive has running post-adjust c1 (mount stripped, hook carries --rootdisk) and a stopped helper;
	// - podStale is gone.
	livePostAdjustC1 := &api.Container{
		Id:           "ctr-c1",
		PodSandboxId: podLive.Id,
		Name:         "c1",
		State:        api.ContainerState_CONTAINER_RUNNING,
		Hooks:        respC1.GetAdjust().GetHooks(),
	}
	stoppedHelper := &api.Container{
		Id:           "ctr-c2-stopped",
		PodSandboxId: podLive.Id,
		Name:         "c2",
		State:        api.ContainerState_CONTAINER_STOPPED,
		Hooks:        respC1.GetAdjust().GetHooks(),
	}
	syncBefore := nri.SyncCount()
	nri.SetSyncState([]*api.PodSandbox{podLive}, []*api.Container{livePostAdjustC1, stoppedHelper})
	nri.Start()

	dp.WaitForReady(10 * time.Second)
	waitUntil(t, 5*time.Second, "Synchronize completed on reconnect", func() bool {
		return nri.SyncCount() > syncBefore
	})

	// Rebuilt claim must block c2 from stealing live c1's rootdisk.
	c2 := &api.Container{
		Id: "ctr-c2-new", PodSandboxId: podLive.Id, Name: "c2",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: liveSrc}},
	}
	if _, err := nri.CreateContainer(ctx, podLive, c2); err == nil {
		t.Fatal("expected Synchronize on reconnect to block c2 from claiming c1's rootdisk")
	}

	// Stale pod not in Synchronize snapshot must have had its claim cleared.
	staleNew := &api.Container{
		Id: "ctr-stale-new", PodSandboxId: podStale.Id, Name: "new",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: staleSrc}},
	}
	if _, err := nri.CreateContainer(ctx, podStale, staleNew); err != nil {
		t.Fatalf("expected stale pod claim to be cleared after reconnect Synchronize, got: %v", err)
	}

	dp.StopGracefully(syscall.SIGTERM)

	// 5. Stalled / blackholed socket (listening but never accepting/responding) must not hang SIGTERM shutdown.
	t.Run("stalled NRI socket shuts down cleanly on SIGTERM", func(t *testing.T) {
		sockDir := shortTempDir(t, "onri-stall-*")
		stallSock := filepath.Join(sockDir, "stall.sock")
		ln, err := net.Listen("unix", stallSock)
		if err != nil {
			t.Fatalf("listen stall socket: %v", err)
		}
		// Intentionally accept and hold connections silent without speaking ttrpc.
		var connsMu sync.Mutex
		var conns []net.Conn
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				connsMu.Lock()
				conns = append(conns, c)
				connsMu.Unlock()
			}
		}()
		t.Cleanup(func() {
			_ = ln.Close()
			connsMu.Lock()
			for _, c := range conns {
				_ = c.Close()
			}
			connsMu.Unlock()
		})

		sd := t.TempDir()
		sReady := filepath.Join(sd, "ready")
		sLive := filepath.Join(sd, "live")
		sHook := filepath.Join(sd, "hook")
		dpStall := startDaemon(t, daemonConfig{
			SocketPath: stallSock,
			HookPath:   sHook,
			ReadyFile:  sReady,
			LiveFile:   sLive,
			KubeletDir: overlay.DefaultKubeletDir,
		})
		dpStall.WaitForAlive(10 * time.Second)
		// Wait briefly for the daemon to dial the stalled socket.
		waitUntil(t, 5*time.Second, "daemon dialed stalled socket", func() bool {
			connsMu.Lock()
			defer connsMu.Unlock()
			return len(conns) > 0
		})
		// SIGTERM must cancel the stuck handshake promptly and clean up live/ready files.
		dpStall.StopGracefully(syscall.SIGTERM)
		for _, f := range []string{sReady, sLive} {
			if _, err := os.Lstat(f); !os.IsNotExist(err) {
				t.Fatalf("orphan file %s remained after SIGTERM on stalled socket", f)
			}
		}
	})
}

func TestE2E_DaemonSIGKILLCrashRecoveryAndSymlinkDefense(t *testing.T) {
	workDir := t.TempDir()
	hookDir := filepath.Join(workDir, "bin")
	hookPath := filepath.Join(hookDir, "overlay-nri")
	readyFile := filepath.Join(workDir, "ready")
	liveFile := filepath.Join(workDir, "live")

	nri := newNRIHarness(t, true)

	// 1. Start Daemon 1, claim a rootdisk, then SIGKILL (simulating OOM / sudden node crash).
	dp1 := startDaemon(t, daemonConfig{
		SocketPath: nri.SocketPath(),
		HookPath:   hookPath,
		ReadyFile:  readyFile,
		LiveFile:   liveFile,
		KubeletDir: overlay.DefaultKubeletDir,
	})
	dp1.WaitForReady(10 * time.Second)

	const uid = "uid-crash"
	const src = "/var/lib/kubelet/pods/" + uid + "/volumes/kubernetes.io~csi/pvc-crash/mount"
	pod := &api.PodSandbox{
		Id: "pod-crash", Uid: uid, Namespace: "default", Name: "crash",
		Annotations: map[string]string{
			overlay.AnnotationMountPrefix + "c1": "/mnt/root",
			overlay.AnnotationMountPrefix + "c2": "/mnt/root",
		},
	}
	c1 := &api.Container{
		Id: "ctr-c1", PodSandboxId: pod.Id, Name: "c1",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	resp, err := nri.CreateContainer(t.Context(), pod, c1)
	if err != nil {
		t.Fatalf("CreateContainer(c1): %v", err)
	}
	// Record post-adjustment running container in runtime snapshot for Synchronize on Daemon 2 startup.
	nri.SetSyncState([]*api.PodSandbox{pod}, []*api.Container{{
		Id: "ctr-c1", PodSandboxId: pod.Id, Name: "c1",
		State: api.ContainerState_CONTAINER_RUNNING,
		Hooks: resp.GetAdjust().GetHooks(),
	}})

	if err := dp1.Kill(); err != nil {
		t.Fatalf("SIGKILL daemon 1: %v", err)
	}
	_, _ = dp1.Wait(5 * time.Second)

	// Stale liveFile remains on disk after SIGKILL, yet kernel dropped flock immediately -> --liveness MUST fail!
	if _, err := os.Lstat(liveFile); err != nil {
		t.Fatalf("expected stale liveFile on disk after SIGKILL, got err=%v", err)
	}
	if code, _, _ := runCLI(t, e2eBinPath, nil, "--liveness", "--live-file="+liveFile, "--hook-path="+hookPath); code != 1 {
		t.Fatalf("--liveness after SIGKILL = %d, want 1", code)
	}

	// Plant a crash-leftover installer temp file before starting Daemon 2.
	orphanTmp := filepath.Join(hookDir, ".overlay-nri-12345.overlay-nri.tmp")
	if err := os.WriteFile(orphanTmp, []byte("partial-binary"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 2. Daemon 2 starts cleanly on top of stale liveFile/readyFile, sweeps orphan temp, and rebuilds state.
	dp2 := startDaemon(t, daemonConfig{
		SocketPath: nri.SocketPath(),
		HookPath:   hookPath,
		ReadyFile:  readyFile,
		LiveFile:   liveFile,
		KubeletDir: overlay.DefaultKubeletDir,
	})
	dp2.WaitForAlive(10 * time.Second)
	dp2.WaitForReady(10 * time.Second)

	if _, err := os.Lstat(orphanTmp); !os.IsNotExist(err) {
		t.Fatalf("daemon 2 did not sweep orphan hook tmp after crash: err=%v", err)
	}

	// Rebuilt claim after DaemonSet crash-restart must still protect c1's rootdisk from c2.
	c2 := &api.Container{
		Id: "ctr-c2", PodSandboxId: pod.Id, Name: "c2",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, err := nri.CreateContainer(t.Context(), pod, c2); err == nil {
		t.Fatal("expected c2 to be blocked after daemon crash recovery via Synchronize")
	}
	dp2.StopGracefully(syscall.SIGTERM)

	// 3. Symlink planting defense for --hook-path, --ready-file, and --live-file.
	t.Run("planted symlinks never redirect daemon writes or unlinks", func(t *testing.T) {
		symDir := t.TempDir()
		victim := filepath.Join(symDir, "victim.txt")
		if err := os.WriteFile(victim, []byte("untouched-canary"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Symlinked --live-file must fail closed and leave victim untouched.
		symLive := filepath.Join(symDir, "live-link")
		if err := os.Symlink(victim, symLive); err != nil {
			t.Fatal(err)
		}
		code, _, _ := runCLI(t, e2eBinPath, nil,
			"--socket-path="+nri.SocketPath(),
			"--hook-path="+filepath.Join(symDir, "hook-safe"),
			"--ready-file="+filepath.Join(symDir, "ready-safe"),
			"--live-file="+symLive,
		)
		if code != 1 {
			t.Fatalf("daemon with symlinked --live-file exited %d, want 1", code)
		}
		if b, err := os.ReadFile(victim); err != nil || string(b) != "untouched-canary" {
			t.Fatalf("victim altered via symlinked liveFile: %q err=%v", string(b), err)
		}

		// Symlinked --hook-path and --ready-file are atomically replaced with regular files without touching victim.
		symHook := filepath.Join(symDir, "hook-link")
		symReady := filepath.Join(symDir, "ready-link")
		realLive := filepath.Join(symDir, "real-live")
		if err := os.Symlink(victim, symHook); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victim, symReady); err != nil {
			t.Fatal(err)
		}
		dpSym := startDaemon(t, daemonConfig{
			SocketPath: nri.SocketPath(),
			HookPath:   symHook,
			ReadyFile:  symReady,
			LiveFile:   realLive,
			KubeletDir: overlay.DefaultKubeletDir,
		})
		dpSym.WaitForReady(10 * time.Second)
		dpSym.StopGracefully(syscall.SIGTERM)

		if b, err := os.ReadFile(victim); err != nil || string(b) != "untouched-canary" {
			t.Fatalf("victim altered via symlinked hook/ready: %q err=%v", string(b), err)
		}
		if fi, err := os.Lstat(symHook); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("symHook not replaced by regular file: %v %v", fi, err)
		}
		if _, err := os.Lstat(symReady); !os.IsNotExist(err) {
			t.Fatalf("symReady not removed cleanly on shutdown: %v", err)
		}
	})
}

func TestE2E_HelmChartRenderingContract(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm CLI not installed")
	}
	chartDir := filepath.Join(repoRoot, "charts", "overlay-nri")

	helmTemplate := func(t *testing.T, extraArgs ...string) string {
		t.Helper()
		args := append([]string{"template", "overlay-nri", chartDir, "--namespace", "kube-system"}, extraArgs...)
		cmd := exec.Command("helm", args...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helm %v failed: %v\n%s", args, err, string(out))
		}
		return string(out)
	}

	t.Run("default zero-port zero-RBAC contract", func(t *testing.T) {
		yamlOut := helmTemplate(t)
		for _, mustHave := range []string{
			"kind: DaemonSet",
			"automountServiceAccountToken: false",
			"enableServiceLinks: false",
			"readOnlyRootFilesystem: true",
			"allowPrivilegeEscalation: false",
			"drop: [\"ALL\"]",
			"add: [\"DAC_OVERRIDE\"]",
			"--kubelet-dir=/var/lib/kubelet",
			"--liveness",
			"--health-check",
		} {
			if !strings.Contains(yamlOut, mustHave) {
				t.Fatalf("default chart missing %q", mustHave)
			}
		}
		for _, mustNotHave := range []string{
			"kind: Service\n",
			"kind: ServiceMonitor",
			"kind: ServiceAccount",
			"kind: ValidatingAdmissionPolicy",
			"containerPort:",
			"--metrics-addr=",
			"--allow-emptydir",
		} {
			if strings.Contains(yamlOut, mustNotHave) {
				t.Fatalf("default zero-port chart unexpectedly rendered %q", mustNotHave)
			}
		}
	})

	t.Run("enterprise features and admission policy with explicit empty exemptGroups", func(t *testing.T) {
		const digest = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
		yamlOut := helmTemplate(t,
			"--set", "image.digest="+digest,
			"--set", "annotationPrefix=custom.io/",
			"--set", "metrics.enabled=true",
			"--set", "metrics.serviceMonitor.enabled=true",
			"--set", "serviceAccount.create=true",
			"--set", "policy.allowedNamespaces={team-a,team-b}",
			"--set", "policy.excludedNamespaces={kube-system}",
			"--set", "policy.allowedRootdiskPrefixes={/var/lib/kubelet/pods/}",
			"--set", "policy.allowEmptyDir=true",
			"--set", "admissionPolicy.enabled=true",
			"--set-json", "admissionPolicy.exemptGroups=[]",
			"--set", "admissionPolicy.exemptServiceAccounts={system:serviceaccount:ops:controller}",
		)
		for _, mustHave := range []string{
			"image: ghcr.io/scclabs/overlay-nri@" + digest,
			"--annotation-prefix=custom.io/",
			"--metrics-addr=0.0.0.0:9090",
			"--allowed-namespaces=team-a,team-b",
			"--excluded-namespaces=kube-system",
			"--allowed-rootdisk-prefixes=/var/lib/kubelet/pods/",
			"--allow-emptydir",
			"kind: Service\n",
			"kind: ServiceMonitor",
			"kind: ServiceAccount",
			"kind: ValidatingAdmissionPolicy\n",
			"kind: ValidatingAdmissionPolicyBinding",
			`["system:serviceaccount:ops:controller"]`,
			`[].exists(g, g in request.userInfo.groups)`,
			`"custom.io/"`,
		} {
			if !strings.Contains(yamlOut, mustHave) {
				t.Fatalf("enterprise chart missing %q\nrendered:\n%s", mustHave, yamlOut)
			}
		}
		if strings.Contains(yamlOut, "system:masters") {
			t.Fatal("explicit empty exemptGroups fell back to system:masters")
		}
	})
}
