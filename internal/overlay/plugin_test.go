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
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
)

func TestParseContainerConfig(t *testing.T) {
	t.Run("opt-in absent returns nil", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{"other": "1"}, "devbox")
		if err != nil || cfg != nil {
			t.Fatalf("got (%+v, %v), want (nil, nil)", cfg, err)
		}
	})

	t.Run("single mount annotation succeeds", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk",
		}, "devbox")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.MountPath != "/mnt/.devbox-rootdisk" || cfg.Reset || cfg.ShmSizePercent != 0 {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("full options parsed", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "app":          "/mnt/rootdisk",
			AnnotationResetPrefix + "app":          "true",
			AnnotationShmSizePercentPrefix + "app": "75",
			AnnotationBaseImagePrefix + "app":      "ubuntu:24.04",
			AnnotationBaseDigestPrefix + "app":     "sha256:abc",
		}, "app")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if cfg.MountPath != "/mnt/rootdisk" || !cfg.Reset || cfg.ShmSizePercent != 75 ||
			cfg.BaseImage != "ubuntu:24.04" || cfg.BaseDigest != "sha256:abc" {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	for _, bad := range []string{"", "/", "relative/path", "/a/../b", "/a//b", "/a,b"} {
		t.Run("rejects bad mount "+bad, func(t *testing.T) {
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("expected error for mount %q", bad)
			}
		})
	}

	t.Run("rejects bad shm percent", func(t *testing.T) {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":          "/mnt/root",
			AnnotationShmSizePercentPrefix + "devbox": "101",
		}, "devbox"); err == nil {
			t.Fatal("expected error for shm percent > 100")
		}
	})
}

func TestDirectChildMounts(t *testing.T) {
	sample := `
22 1 0:21 / /run rw,nosuid - tmpfs tmpfs rw
100 22 0:50 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs rw - overlay overlay rw
101 100 0:51 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/proc rw - proc proc rw
102 101 0:52 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/proc/driver/nvidia ro - bind bind ro
103 100 0:53 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/dev rw - tmpfs tmpfs rw
104 103 0:54 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/dev/shm rw - tmpfs tmpfs rw
105 100 8:1 /etc/hosts /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/etc/hosts rw - ext4 /dev/sda1 rw
106 100 8:1 /usr/bin/nvidia-smi /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs/usr/bin/nvidia-smi ro - ext4 /dev/sda1 ro
`
	entries, err := ParseMountInfo(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("ParseMountInfo: %v", err)
	}
	rootfs := "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs"
	id, children, err := DirectChildMounts(entries, rootfs)
	if err != nil {
		t.Fatalf("DirectChildMounts: %v", err)
	}
	if id != 100 {
		t.Fatalf("rootfs id = %d, want 100", id)
	}
	want := []string{
		rootfs + "/dev",
		rootfs + "/etc/hosts",
		rootfs + "/proc",
		rootfs + "/usr/bin/nvidia-smi",
	}
	var got []string
	for _, c := range children {
		got = append(got, c.Target)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("DirectChildMounts = %v, want %v", got, want)
	}
}

func TestPluginCreateContainer(t *testing.T) {
	p := &Plugin{HookPath: "/opt/overlay-nri/bin/overlay-nri"}

	t.Run("ignores non-annotated pod", func(t *testing.T) {
		adj, upd, err := p.CreateContainer(t.Context(),
			&api.PodSandbox{Namespace: "default", Name: "plain"},
			&api.Container{Name: "app"})
		if err != nil || adj != nil || upd != nil {
			t.Fatalf("got (%v, %v, %v), want nil", adj, upd, err)
		}
	})

	t.Run("removes rootdisk mount and injects createContainer hook", func(t *testing.T) {
		pod := &api.PodSandbox{
			Namespace: "team-a",
			Name:      "box-1",
			Annotations: map[string]string{
				AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
				AnnotationResetPrefix + "devbox":          "true",
				AnnotationShmSizePercentPrefix + "devbox": "50",
				AnnotationBaseImagePrefix + "devbox":      "nvcr.io/nvidia/pytorch:25.08-py3",
				AnnotationBaseDigestPrefix + "devbox":     "sha256:deadbeef",
			},
		}
		ctr := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/.devbox-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
				{Destination: "/dev/shm", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/shm"},
			},
			Linux: &api.LinuxContainer{
				Resources: &api.LinuxResources{
					Memory: &api.LinuxMemory{
						Limit: api.Int64(16 << 30),
					},
				},
			},
		}

		adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		if adj == nil {
			t.Fatal("expected non-nil ContainerAdjustment")
		}
		removed := false
		for _, m := range adj.GetMounts() {
			if dst, ok := m.IsMarkedForRemoval(); ok && dst == "/mnt/.devbox-rootdisk" {
				removed = true
			}
		}
		if !removed {
			t.Fatalf("expected /mnt/.devbox-rootdisk to be marked for removal, mounts=%+v", adj.GetMounts())
		}
		hooks := adj.GetHooks().GetCreateContainer()
		if len(hooks) != 1 {
			t.Fatalf("expected 1 CreateContainer hook, got %d", len(hooks))
		}
		args := hooks[0].GetArgs()
		for _, want := range []string{
			"--oci-hook",
			"--rootdisk=/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount",
			"--image=nvcr.io/nvidia/pytorch:25.08-py3",
			"--digest=sha256:deadbeef",
			"--reset",
			"--shm-bytes=8589934592",
		} {
			if !slices.Contains(args, want) {
				t.Fatalf("hook args %v missing %q", args, want)
			}
		}
	})

	t.Run("extracts digest from NRI Container.Image when annotations omit it", func(t *testing.T) {
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "notebook",
			Annotations: map[string]string{
				AnnotationMountPrefix + "app": "/mnt/persist",
			},
		}
		ctr := &api.Container{
			Name:  "app",
			Image: &api.Image{Name: "ubuntu:24.04", Digest: "sha256:123456"},
			Mounts: []*api.Mount{
				{Destination: "/mnt/persist", Source: "/var/lib/kubelet/pods/u2/volumes/csi/pvc2/mount"},
			},
		}
		adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		args := adj.GetHooks().GetCreateContainer()[0].GetArgs()
		if !slices.Contains(args, "--image=ubuntu:24.04") || !slices.Contains(args, "--digest=sha256:123456") {
			t.Fatalf("unexpected hook args: %v", args)
		}
	})

	t.Run("fails when configured mount path is missing from container mounts", func(t *testing.T) {
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "missing",
			Annotations: map[string]string{
				AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk",
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, &api.Container{Name: "devbox"}); err == nil {
			t.Fatal("expected error when volume mount is missing")
		}
	})
}

func TestAdversarialAnnotationAndMountValidation(t *testing.T) {
	p := &Plugin{HookPath: DefaultHookPath}

	badMountPaths := []string{
		"", "/", "relative/path", "/a/../b", "/a/./b", "/a//b", "/a,b", `/a\b`, "/a:b",
		"/mnt/root\n--privileged", "/mnt/root\x00", "/mnt/root\r", "/mnt/root\r/sub",
		"/proc", "/proc/self", "/sys", "/sys/fs/cgroup", "/dev", "/dev/shm",
		"/etc/hosts", "/etc/resolv.conf", "/etc/hostname",
		strings.Repeat("/a", 2100),
	}
	for _, bad := range badMountPaths {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox": bad,
		}, "devbox"); err == nil {
			t.Fatalf("ParseContainerConfig accepted malicious mount %q", bad)
		}
	}

	badBaseImages := []string{
		"ubuntu:24.04\n--reset",
		"ubuntu:24.04\x00evil",
		"ubuntu 24.04",
		strings.Repeat("a", 600),
	}
	for _, bad := range badBaseImages {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":     "/mnt/root",
			AnnotationBaseImagePrefix + "devbox": bad,
		}, "devbox"); err == nil {
			t.Fatalf("ParseContainerConfig accepted malicious base-image %q", bad)
		}
	}

	badDigests := []string{
		"notadigest",
		"sha256:",
		":abc",
		"sha256:../etc/passwd",
		"sha256:abc,userxattr",
		"sha256:abc\n--reset",
		"sha256:abc\x00",
		"SHA256:abc",
		strings.Repeat("a", 600),
	}
	for _, bad := range badDigests {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":      "/mnt/root",
			AnnotationBaseDigestPrefix + "devbox": bad,
		}, "devbox"); err == nil {
			t.Fatalf("ParseContainerConfig accepted malicious base-digest %q", bad)
		}
	}

	badHostSources := []string{
		"", "/", "relative/disk", "/var/lib/kubelet/../etc",
		"/var/lib/kubelet/pods/u1/disk,upperdir=/etc",
		`/var/lib/kubelet/pods/u1/disk\escape`,
		"/var/lib/kubelet/pods/u1/disk\n/etc",
		"/var/lib/kubelet/pods/u1/disk\x00",
		"/etc", "/proc", "/proc/1", "/sys", "/dev", "/var/lib/kubelet", "/var/run", "/run",
	}
	for _, badSrc := range badHostSources {
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "evil",
			Annotations: map[string]string{
				AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk",
			},
		}
		ctr := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/.devbox-rootdisk", Source: badSrc},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, ctr); err == nil {
			t.Fatalf("CreateContainer accepted unsafe rootdisk source %q", badSrc)
		}
	}

	t.Run("rejects read-only rootdisk mount", func(t *testing.T) {
		pod := &api.PodSandbox{
			Namespace:   "default",
			Name:        "ro-disk",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk"},
		}
		ctr := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{
					Destination: "/mnt/.devbox-rootdisk",
					Source:      "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount",
					Options:     []string{"rbind", "ro"},
				},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, ctr); err == nil {
			t.Fatal("expected error for read-only rootdisk mount")
		}
	})

	t.Run("rejects unsafe HookPath", func(t *testing.T) {
		for _, badHook := range []string{"relative/hook", "/opt/../evil", "/opt/hook,bad", "/opt/hook\n"} {
			badPlugin := &Plugin{HookPath: badHook}
			pod := &api.PodSandbox{
				Namespace:   "default",
				Name:        "hook-test",
				Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk"},
			}
			ctr := &api.Container{
				Name: "devbox",
				Mounts: []*api.Mount{
					{Destination: "/mnt/.devbox-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
				},
			}
			if _, _, err := badPlugin.CreateContainer(t.Context(), pod, ctr); err == nil {
				t.Fatalf("expected error for unsafe HookPath %q", badHook)
			}
		}
	})

	t.Run("rejects control chars in CRI image metadata", func(t *testing.T) {
		pod := &api.PodSandbox{
			Namespace:   "default",
			Name:        "img-ctrl",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk"},
		}
		ctr := &api.Container{
			Name:        "devbox",
			Annotations: map[string]string{"io.kubernetes.cri.image-name": "ubuntu:24.04\n--evil"},
			Mounts: []*api.Mount{
				{Destination: "/mnt/.devbox-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, ctr); err == nil {
			t.Fatal("expected error for control characters in CRI image metadata")
		}
	})

	t.Run("computeShmBytes does not overflow on MaxInt64", func(t *testing.T) {
		ctr := &api.Container{
			Linux: &api.LinuxContainer{
				Resources: &api.LinuxResources{
					Memory: &api.LinuxMemory{Limit: api.Int64(math.MaxInt64)},
				},
			},
		}
		got := computeShmBytes(50, ctr)
		if got <= 0 {
			t.Fatalf("computeShmBytes overflowed: got %d", got)
		}
	})
}

func TestDirectChildMountsFromReaderConsistency(t *testing.T) {
	rootfs := "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs"
	sample := `
22 1 0:21 / /run rw,nosuid - tmpfs tmpfs rw
50 22 0:40 / ` + rootfs + ` rw - overlay overlay rw
51 50 0:41 / ` + rootfs + `/stale rw - tmpfs tmpfs rw
100 22 0:50 / ` + rootfs + ` rw - overlay overlay rw
101 100 0:51 / ` + rootfs + `/proc rw - proc proc rw
102 101 0:52 / ` + rootfs + `/proc/driver/nvidia ro - bind bind ro
103 100 0:53 / ` + rootfs + `/mnt/with\040space rw - tmpfs tmpfs rw
104 100 8:1 /etc/hosts ` + rootfs + `/etc/hosts rw - ext4 /dev/sda1 rw
200 22 0:60 / /var/lib/kubelet/pods/other/mount rw - tmpfs tmpfs rw
`
	entries, err := ParseMountInfo(strings.NewReader(sample))
	if err != nil {
		t.Fatalf("ParseMountInfo: %v", err)
	}
	wantID, wantChildren, err := DirectChildMounts(entries, rootfs)
	if err != nil {
		t.Fatalf("DirectChildMounts: %v", err)
	}
	gotID, gotChildren, err := DirectChildMountsFromReader(strings.NewReader(sample), rootfs)
	if err != nil {
		t.Fatalf("DirectChildMountsFromReader: %v", err)
	}
	if gotID != wantID || !slices.Equal(gotChildren, wantChildren) {
		t.Fatalf("mismatch:\ngot=(%d, %+v)\nwant=(%d, %+v)", gotID, gotChildren, wantID, wantChildren)
	}

	// Reject NUL byte escapes and overflowing mount IDs.
	badSamples := []string{
		"100 22 0:50 / " + rootfs + `\000evil rw - tmpfs tmpfs rw`,
		"9999999999999999999999999999 22 0:50 / " + rootfs + " rw - tmpfs tmpfs rw",
	}
	for _, bad := range badSamples {
		if _, err := ParseMountInfo(strings.NewReader(bad)); err == nil {
			t.Fatalf("ParseMountInfo accepted malformed line %q", bad)
		}
		if _, _, err := DirectChildMountsFromReader(strings.NewReader(bad), rootfs); err == nil {
			t.Fatalf("DirectChildMountsFromReader accepted malformed line %q", bad)
		}
	}
}

func TestCreateContainerScale10kChurn(t *testing.T) {
	p := &Plugin{HookPath: DefaultHookPath}
	for i := range 10000 {
		pod, ctr := makeBenchPodAndContainer(i%10 == 0, i)
		adj, upd, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer(%d): %v", i, err)
		}
		if i%10 == 0 && adj == nil {
			t.Fatalf("CreateContainer(%d): expected adjustment for opted-in container", i)
		}
		if i%10 != 0 && (adj != nil || upd != nil) {
			t.Fatalf("CreateContainer(%d): expected nil for non-opted-in container", i)
		}
	}
}

func TestParseByteSize(t *testing.T) {
	valid := []struct {
		in   string
		want int64
	}{
		{"4096", 4096},
		{"8193", 8192},
		{"4Ki", 4096},
		{"5K", 4096},
		{"5k", 4096},
		{"64Mi", 64 << 20},
		{" 64Mi ", 64 << 20},
		{"2Gi", 2 << 30},
		{"1Ti", 1 << 40},
		{"1Pi", 1 << 50},
		{"1M", (1000 * 1000 / 4096) * 4096},
		{"1G", (1000 * 1000 * 1000 / 4096) * 4096},
		{"1T", (1000 * 1000 * 1000 * 1000 / 4096) * 4096},
		{"1P", (1000 * 1000 * 1000 * 1000 * 1000 / 4096) * 4096},
		{"9223372036854775807", (math.MaxInt64 / 4096) * 4096},
	}
	for _, tc := range valid {
		t.Run("valid_"+strings.TrimSpace(tc.in), func(t *testing.T) {
			got, err := ParseByteSize(tc.in)
			if err != nil {
				t.Fatalf("ParseByteSize(%q) error = %v", tc.in, err)
			}
			if got != tc.want {
				t.Fatalf("ParseByteSize(%q) = %d, want %d", tc.in, got, tc.want)
			}
		})
	}

	invalid := []string{
		"", "   ", "0", "0Mi", "-4096", "-1Gi", "+4096",
		"4095", "4K", "1Ki",
		"64m", "64mi", "64MiB", "64 Mi", "1.5Gi", "Mi", "Ei", "1Ei",
		"9000Pi", "9223372036854775808",
		"64Mi\n", "64Mi\x00", "64Mi\t",
	}
	for _, in := range invalid {
		t.Run("invalid_"+in, func(t *testing.T) {
			if got, err := ParseByteSize(in); err == nil {
				t.Fatalf("ParseByteSize(%q) = %d, want error", in, got)
			}
		})
	}
}

func TestParseV2Annotations(t *testing.T) {
	t.Run("parses all v0.2 annotations", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":            "/mnt/.devbox-rootdisk",
			AnnotationResetGenerationPrefix + "devbox":  "gen-2026-01",
			AnnotationOnDigestMismatchPrefix + "devbox": "reset",
			AnnotationShmSizePrefix + "devbox":          "256Mi",
			AnnotationEphemeralPathsPrefix + "devbox":   "/tmp, /var/cache , /tmp/",
			AnnotationLowerMountsPrefix + "devbox":      "/opt/sdk/,/opt/models,/opt/sdk",
			AnnotationSubDirPrefix + "devbox":           "team-a/ws-1",
			AnnotationVolatilePrefix + "devbox":         "true",
		}, "devbox")
		if err != nil {
			t.Fatalf("ParseContainerConfig: %v", err)
		}
		if cfg.ResetGeneration != "gen-2026-01" ||
			cfg.OnDigestMismatch != "reset" ||
			cfg.ShmSizeBytes != 256<<20 ||
			!slices.Equal(cfg.EphemeralPaths, []string{"/tmp", "/var/cache"}) ||
			!slices.Equal(cfg.LowerMounts, []string{"/opt/sdk", "/opt/models"}) ||
			cfg.SubDir != "team-a/ws-1" ||
			!cfg.Volatile {
			t.Fatalf("unexpected config: %+v", cfg)
		}
	})

	t.Run("defaults on-digest-mismatch to fail", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox": "/mnt/.devbox-rootdisk",
		}, "devbox")
		if err != nil {
			t.Fatalf("ParseContainerConfig: %v", err)
		}
		if cfg.OnDigestMismatch != "fail" {
			t.Fatalf("OnDigestMismatch = %q, want %q", cfg.OnDigestMismatch, "fail")
		}
	})

	t.Run("rejects mutually exclusive shm-size and shm-size-percent", func(t *testing.T) {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
			AnnotationShmSizePrefix + "devbox":        "64Mi",
			AnnotationShmSizePercentPrefix + "devbox": "50",
		}, "devbox"); err == nil {
			t.Fatal("expected mutual exclusion error for shm-size and shm-size-percent")
		}
		// Empty shm-size-percent alongside valid shm-size is allowed.
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
			AnnotationShmSizePrefix + "devbox":        "64Mi",
			AnnotationShmSizePercentPrefix + "devbox": "",
		}, "devbox")
		if err != nil || cfg.ShmSizeBytes != 64<<20 {
			t.Fatalf("got (%+v, %v), want 64Mi", cfg, err)
		}
	})

	t.Run("validates reset-generation", func(t *testing.T) {
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":           "/mnt/r",
			AnnotationResetGenerationPrefix + "devbox": strings.Repeat("a", 128),
		}, "devbox"); err != nil {
			t.Fatalf("128-char reset-generation rejected: %v", err)
		}
		for _, bad := range []string{"gen 1", "gen\t1", "gen\n1", "gen\x001", strings.Repeat("a", 129)} {
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":           "/mnt/r",
				AnnotationResetGenerationPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("expected error for reset-generation %q", bad)
			}
		}
	})

	t.Run("validates on-digest-mismatch", func(t *testing.T) {
		for _, okVal := range []string{"fail", "reset", "allow"} {
			cfg, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":            "/mnt/r",
				AnnotationOnDigestMismatchPrefix + "devbox": okVal,
			}, "devbox")
			if err != nil || cfg.OnDigestMismatch != okVal {
				t.Fatalf("got (%+v, %v), want %q", cfg, err, okVal)
			}
		}
		for _, bad := range []string{"ignore", "FAIL", "reset\n", "allow\x00"} {
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":            "/mnt/r",
				AnnotationOnDigestMismatchPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("expected error for on-digest-mismatch %q", bad)
			}
		}
	})

	t.Run("validates ephemeral-paths and lower-mounts CSV", func(t *testing.T) {
		badCSV := []string{
			"/tmp,", ",/tmp", "/tmp,,/var/tmp", "/tmp, ,/var/tmp",
			"relative", "/a/../b", "/a:b", `/a\b`, "/tmp\n/var",
			"/dev/shm", "/proc/self", "/sys/fs", "/etc/hosts", "/etc/resolv.conf", "/etc/hostname",
			"/mnt/.devbox-rootdisk",
		}
		for _, bad := range badCSV {
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
				AnnotationEphemeralPathsPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("ephemeral-paths accepted %q", bad)
			}
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":       "/mnt/.devbox-rootdisk",
				AnnotationLowerMountsPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("lower-mounts accepted %q", bad)
			}
		}

		var eph32, eph33 []string
		for i := range 33 {
			p := "/ep/" + string(rune('a'+i/26)) + string(rune('a'+i%26))
			if i < 32 {
				eph32 = append(eph32, p)
			}
			eph33 = append(eph33, p)
		}
		if cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
			AnnotationEphemeralPathsPrefix + "devbox": strings.Join(eph32, ","),
		}, "devbox"); err != nil || len(cfg.EphemeralPaths) != 32 {
			t.Fatalf("32 ephemeral-paths failed: (%+v, %v)", cfg, err)
		}
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
			AnnotationEphemeralPathsPrefix + "devbox": strings.Join(eph33, ","),
		}, "devbox"); err == nil {
			t.Fatal("expected error for > 32 ephemeral-paths")
		}

		if cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":       "/mnt/.devbox-rootdisk",
			AnnotationLowerMountsPrefix + "devbox": strings.Join(eph32[:16], ","),
		}, "devbox"); err != nil || len(cfg.LowerMounts) != 16 {
			t.Fatalf("16 lower-mounts failed: (%+v, %v)", cfg, err)
		}
		if _, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":       "/mnt/.devbox-rootdisk",
			AnnotationLowerMountsPrefix + "devbox": strings.Join(eph32[:17], ","),
		}, "devbox"); err == nil {
			t.Fatal("expected error for > 16 lower-mounts")
		}
	})

	t.Run("validates subdir and ValidateSubDir", func(t *testing.T) {
		for _, okDir := range []string{"ws1", "team-a/devbox", ".hidden/dir", "..foo", strings.Repeat("a", 256)} {
			if err := ValidateSubDir(okDir); err != nil {
				t.Fatalf("ValidateSubDir(%q) unexpected error: %v", okDir, err)
			}
		}
		badSubDirs := []string{
			"", "   ", "/abs", "trailing/", "a//b", "a/./b", "a/../b", ".", "..",
			"a,b", `a\b`, "a:b", "a\nb", "a\x00b", strings.Repeat("a", 257),
		}
		for _, bad := range badSubDirs {
			if err := ValidateSubDir(bad); err == nil {
				t.Fatalf("ValidateSubDir(%q) expected error", bad)
			}
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":  "/mnt/r",
				AnnotationSubDirPrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("ParseContainerConfig accepted bad subdir %q", bad)
			}
		}
	})

	t.Run("validates volatile", func(t *testing.T) {
		cfg, err := ParseContainerConfig(map[string]string{
			AnnotationMountPrefix + "devbox":    "/mnt/r",
			AnnotationVolatilePrefix + "devbox": "true",
		}, "devbox")
		if err != nil || !cfg.Volatile {
			t.Fatalf("got (%+v, %v), want Volatile=true", cfg, err)
		}
		for _, bad := range []string{"yes", "2", "true\n", "false\x00"} {
			if _, err := ParseContainerConfig(map[string]string{
				AnnotationMountPrefix + "devbox":    "/mnt/r",
				AnnotationVolatilePrefix + "devbox": bad,
			}, "devbox"); err == nil {
				t.Fatalf("expected error for volatile %q", bad)
			}
		}
	})
}

func TestValidateAllowedPrefixAndMatchPathPrefix(t *testing.T) {
	for _, ok := range []string{"/var/lib/kubelet/pods/", "/var/lib/kubelet/pods", "/mnt/disks:0"} {
		if err := ValidateAllowedPrefix(ok); err != nil {
			t.Fatalf("ValidateAllowedPrefix(%q) error: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "   ", "/", "relative/path", "/a/../b", "/a//b", "/a,b", `/a\b`, "/a\nb"} {
		if err := ValidateAllowedPrefix(bad); err == nil {
			t.Fatalf("ValidateAllowedPrefix(%q) expected error", bad)
		}
	}

	cases := []struct {
		target string
		prefix string
		want   bool
	}{
		{"/var/lib/kubelet/pods/u1/mount", "/var/lib/kubelet/pods/", true},
		{"/var/lib/kubelet/pods/u1/mount", "/var/lib/kubelet/pods", true},
		{"/var/lib/kubelet/pods", "/var/lib/kubelet/pods/", true},
		{"/var/lib/kubelet/pods-evil/u1", "/var/lib/kubelet/pods", false},
		{"/var/lib/kubelet/pods-evil/u1", "/var/lib/kubelet/pods/", false},
		{"/anything/here", "/", true},
		{"relative/path", "/anything", false},
		{"/anything", "", false},
		{"", "/anything", false},
	}
	for _, tc := range cases {
		if got := MatchPathPrefix(tc.target, tc.prefix); got != tc.want {
			t.Fatalf("MatchPathPrefix(%q, %q) = %v, want %v", tc.target, tc.prefix, got, tc.want)
		}
	}
}

func TestPluginV2Features(t *testing.T) {
	t.Run("emits v0.2 hook args, lower-mounts (ro allowed), ephemeral-paths, timeout, and status env", func(t *testing.T) {
		var logBuf bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logBuf, nil))
		m := NewMetrics("0.2.0")
		p := &Plugin{
			HookPath:        "/opt/overlay-nri/bin/overlay-nri",
			HookTimeout:     30 * time.Second,
			InjectStatusEnv: true,
			Metrics:         m,
			Logger:          logger,
		}
		pod := &api.PodSandbox{
			Namespace: "team-a",
			Name:      "devbox-1",
			Annotations: map[string]string{
				AnnotationMountPrefix + "devbox":            "/mnt/.devbox-rootdisk",
				AnnotationSubDirPrefix + "devbox":           "team-a/ws-1",
				AnnotationLowerMountsPrefix + "devbox":      "/opt/sdk,/opt/models",
				AnnotationEphemeralPathsPrefix + "devbox":   "/tmp,/var/cache,/already",
				AnnotationResetPrefix + "devbox":            "true",
				AnnotationResetGenerationPrefix + "devbox":  "gen-2",
				AnnotationOnDigestMismatchPrefix + "devbox": "allow",
				AnnotationVolatilePrefix + "devbox":         "true",
				AnnotationShmSizePrefix + "devbox":          "128Mi",
				AnnotationBaseImagePrefix + "devbox":        "ubuntu:24.04",
				AnnotationBaseDigestPrefix + "devbox":       "sha256:beef",
			},
		}
		ctr := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/.devbox-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/root/mount"},
				{Destination: "/opt/sdk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/sdk/mount", Options: []string{"ro", "rbind"}},
				{Destination: "/opt/models", Source: "/var/lib/kubelet/pods/u1/volumes/csi/models/mount", Options: []string{"ro"}},
				{Destination: "/already", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/already"},
			},
		}

		adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}

		var removed []string
		var addedTmpfs []string
		for _, mnt := range adj.GetMounts() {
			if dst, ok := mnt.IsMarkedForRemoval(); ok {
				removed = append(removed, dst)
				continue
			}
			if mnt.GetType() == "tmpfs" && mnt.GetSource() == "tmpfs" {
				if !slices.Equal(mnt.GetOptions(), []string{"rw", "nosuid", "nodev", "relatime"}) {
					t.Fatalf("unexpected ephemeral options for %s: %v", mnt.GetDestination(), mnt.GetOptions())
				}
				addedTmpfs = append(addedTmpfs, mnt.GetDestination())
			}
		}
		if !slices.Equal(removed, []string{"/mnt/.devbox-rootdisk", "/opt/sdk", "/opt/models"}) {
			t.Fatalf("removed mounts = %v", removed)
		}
		if !slices.Equal(addedTmpfs, []string{"/tmp", "/var/cache"}) {
			t.Fatalf("added tmpfs mounts = %v, want [/tmp /var/cache]", addedTmpfs)
		}
		if !strings.Contains(logBuf.String(), "/already") {
			t.Fatalf("expected log about skipping /already, got %q", logBuf.String())
		}

		hooks := adj.GetHooks().GetCreateContainer()
		if len(hooks) != 1 {
			t.Fatalf("got %d hooks, want 1", len(hooks))
		}
		if hooks[0].GetTimeout() == nil || hooks[0].GetTimeout().GetValue() != 30 {
			t.Fatalf("hook timeout = %v, want 30", hooks[0].GetTimeout())
		}
		wantArgs := []string{
			"/opt/overlay-nri/bin/overlay-nri",
			"--oci-hook",
			"--rootdisk=/var/lib/kubelet/pods/u1/volumes/csi/root/mount",
			"--subdir=team-a/ws-1",
			"--lower-dir=/var/lib/kubelet/pods/u1/volumes/csi/sdk/mount",
			"--lower-dir=/var/lib/kubelet/pods/u1/volumes/csi/models/mount",
			"--image=ubuntu:24.04",
			"--digest=sha256:beef",
			"--reset",
			"--reset-generation=gen-2",
			"--on-digest-mismatch=allow",
			"--volatile",
			"--shm-bytes=134217728",
		}
		if !slices.Equal(hooks[0].GetArgs(), wantArgs) {
			t.Fatalf("hook args mismatch:\ngot:  %v\nwant: %v", hooks[0].GetArgs(), wantArgs)
		}

		foundEnv := false
		for _, kv := range adj.GetEnv() {
			if kv.GetKey() == "OVERLAY_NRI_ACTIVE" && kv.GetValue() == "1" {
				foundEnv = true
			}
		}
		if !foundEnv {
			t.Fatalf("expected OVERLAY_NRI_ACTIVE=1 in env, got %+v", adj.GetEnv())
		}
	})

	t.Run("omits --on-digest-mismatch when fail and clamps sub-second HookTimeout to 1s", func(t *testing.T) {
		p := &Plugin{
			HookPath:    DefaultHookPath,
			HookTimeout: 250 * time.Millisecond,
		}
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "p1",
			Annotations: map[string]string{
				AnnotationMountPrefix + "app":            "/mnt/root",
				AnnotationOnDigestMismatchPrefix + "app": "fail",
			},
		}
		ctr := &api.Container{
			Name: "app",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			},
		}
		adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		hook := adj.GetHooks().GetCreateContainer()[0]
		if hook.GetTimeout() == nil || hook.GetTimeout().GetValue() != 1 {
			t.Fatalf("hook timeout = %v, want 1", hook.GetTimeout())
		}
		for _, a := range hook.GetArgs() {
			if strings.HasPrefix(a, "--on-digest-mismatch=") {
				t.Fatalf("unexpected %s when mode is fail", a)
			}
		}
		if len(adj.GetEnv()) != 0 {
			t.Fatalf("unexpected env when InjectStatusEnv is false: %+v", adj.GetEnv())
		}
	})

	t.Run("fails when requested lower-mount is missing or invalid", func(t *testing.T) {
		p := &Plugin{HookPath: DefaultHookPath, Metrics: NewMetrics("0.2.0")}
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "missing-lower",
			Annotations: map[string]string{
				AnnotationMountPrefix + "app":       "/mnt/root",
				AnnotationLowerMountsPrefix + "app": "/opt/missing",
			},
		}
		ctr := &api.Container{
			Name: "app",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, ctr); err == nil {
			t.Fatal("expected error for missing lower-mount")
		}
	})

	t.Run("logs WARN when shm-size-percent set without memory limit", func(t *testing.T) {
		var slogBuf bytes.Buffer
		pSlog := &Plugin{
			HookPath: DefaultHookPath,
			Logger:   slog.New(slog.NewTextHandler(&slogBuf, nil)),
		}
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "no-mem",
			Annotations: map[string]string{
				AnnotationMountPrefix + "app":          "/mnt/root",
				AnnotationShmSizePercentPrefix + "app": "50",
			},
		}
		ctr := &api.Container{
			Name: "app",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			},
		}
		if _, _, err := pSlog.CreateContainer(t.Context(), pod, ctr); err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		out := slogBuf.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "memory limit") {
			t.Fatalf("expected WARN about memory limit, got %q", out)
		}

		var logfMsgs []string
		pLogf := &Plugin{
			HookPath: DefaultHookPath,
			Logf: func(format string, args ...any) {
				logfMsgs = append(logfMsgs, format)
			},
		}
		if _, _, err := pLogf.CreateContainer(t.Context(), pod, ctr); err != nil {
			t.Fatalf("CreateContainer(Logf): %v", err)
		}
		if len(logfMsgs) == 0 || !strings.Contains(logfMsgs[0], "WARN") || !strings.Contains(logfMsgs[0], "memory limit") {
			t.Fatalf("expected Logf WARN about memory limit, got %v", logfMsgs)
		}
	})

	t.Run("CRI-O image annotation fallbacks and control char rejection", func(t *testing.T) {
		p := &Plugin{HookPath: DefaultHookPath}
		pod := &api.PodSandbox{
			Namespace: "default",
			Name:      "crio",
			Annotations: map[string]string{
				AnnotationMountPrefix + "app": "/mnt/root",
			},
		}
		ctr := &api.Container{
			Name: "app",
			Annotations: map[string]string{
				"io.kubernetes.cri-o.ImageName": "quay.io/org/app:v2",
				"io.kubernetes.cri-o.ImageRef":  "quay.io/org/app@sha256:0123456789abcdef",
			},
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			},
		}
		adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer: %v", err)
		}
		args := adj.GetHooks().GetCreateContainer()[0].GetArgs()
		if !slices.Contains(args, "--image=quay.io/org/app:v2") || !slices.Contains(args, "--digest=sha256:0123456789abcdef") {
			t.Fatalf("unexpected CRI-O resolved args: %v", args)
		}

		// Bare sha256 digest in ImageRef.
		ctr.Annotations["io.kubernetes.cri-o.ImageRef"] = "sha256:fedcba9876543210"
		adj, _, err = p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer bare digest: %v", err)
		}
		args = adj.GetHooks().GetCreateContainer()[0].GetArgs()
		if !slices.Contains(args, "--digest=sha256:fedcba9876543210") {
			t.Fatalf("unexpected bare CRI-O digest args: %v", args)
		}

		// io.kubernetes.cri.image-name takes precedence over CRI-O annotations.
		ctr.Annotations["io.kubernetes.cri.image-name"] = "docker.io/library/ubuntu@sha256:1111"
		adj, _, err = p.CreateContainer(t.Context(), pod, ctr)
		if err != nil {
			t.Fatalf("CreateContainer containerd precedence: %v", err)
		}
		args = adj.GetHooks().GetCreateContainer()[0].GetArgs()
		if !slices.Contains(args, "--image=docker.io/library/ubuntu") || !slices.Contains(args, "--digest=sha256:1111") {
			t.Fatalf("unexpected precedence args: %v", args)
		}

		// Control characters in CRI-O ImageRef must be rejected.
		ctrBad := &api.Container{
			Name: "app",
			Annotations: map[string]string{
				"io.kubernetes.cri-o.ImageName": "quay.io/org/app:v2",
				"io.kubernetes.cri-o.ImageRef":  "sha256:abc\n--evil",
			},
			Mounts: ctr.Mounts,
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, ctrBad); err == nil {
			t.Fatal("expected error for control characters in CRI-O ImageRef")
		}
	})
}

func TestPluginPolicyEnforcement(t *testing.T) {
	baseCtr := func() *api.Container {
		return &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
				{Destination: "/opt/sdk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/sdk/mount", Options: []string{"ro"}},
			},
		}
	}

	t.Run("excluded and allowed namespaces", func(t *testing.T) {
		m := NewMetrics("0.2.0")
		p := &Plugin{
			HookPath: DefaultHookPath,
			Metrics:  m,
			Policy: Policy{
				AllowedNamespaces:  []string{"team-a", "kube-system"},
				ExcludedNamespaces: []string{"kube-system"},
			},
		}

		// Excluded takes precedence over allowed.
		podExcluded := &api.PodSandbox{
			Namespace:   "kube-system",
			Name:        "p1",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/root"},
		}
		if _, _, err := p.CreateContainer(t.Context(), podExcluded, baseCtr()); err == nil {
			t.Fatal("expected excluded namespace kube-system to be rejected")
		}

		// Non-allowed namespace rejected.
		podOther := &api.PodSandbox{
			Namespace:   "default",
			Name:        "p2",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/root"},
		}
		if _, _, err := p.CreateContainer(t.Context(), podOther, baseCtr()); err == nil {
			t.Fatal("expected non-allowed namespace default to be rejected")
		}

		// Allowed namespace succeeds.
		podOK := &api.PodSandbox{
			Namespace:   "team-a",
			Name:        "p3",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/root"},
		}
		if _, _, err := p.CreateContainer(t.Context(), podOK, baseCtr()); err != nil {
			t.Fatalf("expected allowed namespace team-a to succeed: %v", err)
		}

		// Non-opted-in pod in excluded namespace still passes through untouched.
		plainExcluded := &api.PodSandbox{Namespace: "kube-system", Name: "coredns"}
		if adj, upd, err := p.CreateContainer(t.Context(), plainExcluded, &api.Container{Name: "coredns"}); err != nil || adj != nil || upd != nil {
			t.Fatalf("non-opted-in pod should pass through: (%v, %v, %v)", adj, upd, err)
		}

		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		body := rec.Body.String()
		for _, want := range []string{
			`overlay_nri_create_container_total{result="rejected"} 2`,
			`overlay_nri_create_container_total{result="injected"} 1`,
			`overlay_nri_create_container_total{result="passthrough"} 1`,
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("metrics output missing %q:\n%s", want, body)
			}
		}
	})

	t.Run("rootdisk and lower-dir prefix boundary checks", func(t *testing.T) {
		p := &Plugin{
			HookPath: DefaultHookPath,
			Metrics:  NewMetrics("0.2.0"),
			Policy: Policy{
				AllowedRootdiskPrefixes: []string{"/var/lib/kubelet/pods/"},
			},
		}

		// Directory boundary lookalike (/var/lib/kubelet/pods-evil) must be rejected.
		podBadRoot := &api.PodSandbox{
			Namespace:   "default",
			Name:        "bad-root",
			Annotations: map[string]string{AnnotationMountPrefix + "devbox": "/mnt/root"},
		}
		ctrBadRoot := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods-evil/u1/mount"},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), podBadRoot, ctrBadRoot); err == nil {
			t.Fatal("expected boundary lookalike rootdisk prefix to be rejected")
		}

		// Lower-mount outside allowed prefixes must also be rejected.
		podBadLower := &api.PodSandbox{
			Namespace: "default",
			Name:      "bad-lower",
			Annotations: map[string]string{
				AnnotationMountPrefix + "devbox":       "/mnt/root",
				AnnotationLowerMountsPrefix + "devbox": "/opt/sdk",
			},
		}
		ctrBadLower := &api.Container{
			Name: "devbox",
			Mounts: []*api.Mount{
				{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
				{Destination: "/opt/sdk", Source: "/mnt/host-escape/sdk", Options: []string{"ro"}},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), podBadLower, ctrBadLower); err == nil {
			t.Fatal("expected disallowed lower-mount source to be rejected")
		}

		// Valid rootdisk and lower-mount under allowed prefix succeed.
		ctrOK := baseCtr()
		if _, _, err := p.CreateContainer(t.Context(), podBadLower, ctrOK); err != nil {
			t.Fatalf("expected valid rootdisk and lower-mount to succeed: %v", err)
		}
	})
}

func TestMetrics(t *testing.T) {
	t.Run("nil receiver is safe for all methods", func(t *testing.T) {
		var nilMetrics *Metrics
		nilMetrics.SetConnected(true)
		nilMetrics.IncReconnect()
		nilMetrics.ObserveCreateContainer(MetricResultInjected, time.Millisecond)
		rec := httptest.NewRecorder()
		nilMetrics.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("nil ServeHTTP status = %d, want 503", rec.Code)
		}
	})

	t.Run("emits valid Prometheus 0.0.4 metrics and enforces HTTP method", func(t *testing.T) {
		m := NewMetrics("0.2.0\"rc1\\\nline")
		m.SetConnected(true)
		m.IncReconnect()
		m.IncReconnect()
		m.ObserveCreateContainer(MetricResultInjected, 50*time.Microsecond)
		m.ObserveCreateContainer(MetricResultPassthrough, 1500*time.Microsecond)
		m.ObserveCreateContainer(MetricResultRejected, -5*time.Millisecond) // clamped to 0
		m.ObserveCreateContainer(MetricResultInjected, 10*time.Second)

		postRec := httptest.NewRecorder()
		m.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/metrics", nil))
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST /metrics status = %d, want 405", postRec.Code)
		}

		rec := httptest.NewRecorder()
		m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/plain; version=0.0.4") {
			t.Fatalf("Content-Type = %q", ct)
		}
		body := rec.Body.String()
		for _, want := range []string{
			`overlay_nri_build_info{version="0.2.0\"rc1\\\nline"} 1`,
			"overlay_nri_connected 1\n",
			"overlay_nri_reconnects_total 2\n",
			`overlay_nri_create_container_total{result="injected"} 2`,
			`overlay_nri_create_container_total{result="passthrough"} 1`,
			`overlay_nri_create_container_total{result="rejected"} 1`,
			`overlay_nri_create_container_duration_seconds_bucket{le="0.0001"} 2`,
			`overlay_nri_create_container_duration_seconds_bucket{le="0.005"} 3`,
			`overlay_nri_create_container_duration_seconds_bucket{le="5"} 3`,
			`overlay_nri_create_container_duration_seconds_bucket{le="+Inf"} 4`,
			"overlay_nri_create_container_duration_seconds_count 4\n",
			"overlay_nri_create_container_duration_seconds_sum ",
		} {
			if !strings.Contains(body, want) {
				t.Fatalf("metrics body missing %q:\n%s", want, body)
			}
		}

		m.SetConnected(false)
		rec2 := httptest.NewRecorder()
		m.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if !strings.Contains(rec2.Body.String(), "overlay_nri_connected 0\n") {
			t.Fatalf("expected connected=0 after SetConnected(false):\n%s", rec2.Body.String())
		}
	})

	t.Run("concurrent CreateContainer and ServeHTTP race safety", func(t *testing.T) {
		m := NewMetrics("0.2.0")
		p := &Plugin{HookPath: DefaultHookPath, Metrics: m}
		var wg sync.WaitGroup
		for g := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for i := range 200 {
					pod, ctr := makeBenchPodAndContainer(i%2 == 0, id*1000+i)
					_, _, _ = p.CreateContainer(t.Context(), pod, ctr)
					if i%20 == 0 {
						rec := httptest.NewRecorder()
						m.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
					}
				}
			}(g)
		}
		wg.Wait()
	})
}
