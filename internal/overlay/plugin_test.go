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
	"math"
	"slices"
	"strings"
	"testing"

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
