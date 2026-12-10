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
	"slices"
	"strings"
	"testing"

	"github.com/containerd/nri/pkg/api"
)

func TestMountPointForPathFromReader(t *testing.T) {
	mountinfo := strings.Join([]string{
		"22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw",
		"45 22 0:24 / /run rw,nosuid,nodev shared:2 - tmpfs tmpfs rw",
		"88 45 0:50 / /run/containerd/io.containerd.runtime.v2.task/k8s.io/abc rw,relatime shared:9 - tmpfs tmpfs rw",
	}, "\n")

	cases := []struct {
		path string
		want string
	}{
		{"/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc", "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc"},
		{"/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs", "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc"},
		{"/run/containerd/other-bundle", "/run"},
		{"/var/lib/containerd/bundle", "/"},
	}
	for _, tc := range cases {
		got, err := MountPointForPathFromReader(strings.NewReader(mountinfo), tc.path)
		if err != nil {
			t.Fatalf("MountPointForPathFromReader(%q): %v", tc.path, err)
		}
		if got != tc.want {
			t.Fatalf("MountPointForPathFromReader(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestKubeletPodVolumePathEnforcement(t *testing.T) {
	p := &Plugin{
		Policy: Policy{
			KubeletDir: DefaultKubeletDir,
		},
		Logger: discardLogger(),
	}
	pod := &api.PodSandbox{
		Id:        "pod-1",
		Uid:       "uid-1234",
		Namespace: "default",
		Name:      "devbox-1",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app": "/mnt/root",
		},
	}

	// Reject hostPath outside <kubeletDir>/pods/<uid>/volumes/
	badCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/other-uid/volumes/csi/pvc/mount"},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, badCtr); err == nil {
		t.Fatal("expected rejection for volume belonging to another pod UID")
	}

	// Reject arbitrary host path
	hostCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/srv/host-data"},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, hostCtr); err == nil {
		t.Fatal("expected rejection for host path outside kubelet pod volumes")
	}

	// Accept volume under <kubeletDir>/pods/<uid>/volumes/
	goodCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/uid-1234/volumes/kubernetes.io~csi/pvc-1/mount"},
		},
	}
	adj, _, err := p.CreateContainer(t.Context(), pod, goodCtr)
	if err != nil || adj == nil {
		t.Fatalf("expected valid pod volume to succeed, got (%v, %v)", adj, err)
	}
}

func TestAllowEmptyDirFlagPropagated(t *testing.T) {
	p := &Plugin{
		Policy: Policy{AllowEmptyDir: true},
		Logger: discardLogger(),
	}
	pod := &api.PodSandbox{
		Id:        "pod-ed",
		Namespace: "default",
		Name:      "ed",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app": "/mnt/root",
		},
	}
	ctr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/root"},
		},
	}
	adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}
	args := adj.GetHooks().GetCreateContainer()[0].GetArgs()
	if !slices.Contains(args, "--allow-emptydir") {
		t.Fatalf("expected --allow-emptydir in hook args, got %v", args)
	}
}

func TestResolveContainerImagePrefersCRIDigestOverAnnotation(t *testing.T) {
	cfg := &ContainerConfig{
		BaseImage:  "spoofed/image:latest",
		BaseDigest: "sha256:1111111111111111111111111111111111111111111111111111111111111111",
	}
	ctr := &api.Container{
		Name: "app",
		Image: &api.Image{
			Name:   "real/image:v1",
			Digest: "sha256:2222222222222222222222222222222222222222222222222222222222222222",
		},
	}
	ref, dig, err := resolveContainerImage(cfg, ctr)
	if err != nil {
		t.Fatalf("resolveContainerImage: %v", err)
	}
	if ref != "real/image:v1" {
		t.Fatalf("imageRef = %q, want real/image:v1", ref)
	}
	if dig != "sha256:2222222222222222222222222222222222222222222222222222222222222222" {
		t.Fatalf("imageDigest = %q, want CRI digest", dig)
	}

	// Falls back to annotation when CRI image is nil.
	ref2, dig2, err := resolveContainerImage(cfg, &api.Container{Name: "app"})
	if err != nil {
		t.Fatalf("resolveContainerImage fallback: %v", err)
	}
	if ref2 != cfg.BaseImage || dig2 != cfg.BaseDigest {
		t.Fatalf("fallback got (%q, %q), want (%q, %q)", ref2, dig2, cfg.BaseImage, cfg.BaseDigest)
	}
}

func TestDuplicatePodRootDiskRejectedAndCleanedOnRemovePod(t *testing.T) {
	p := &Plugin{Logger: discardLogger()}
	pod := &api.PodSandbox{
		Id:        "pod-dup",
		Namespace: "default",
		Name:      "dup",
		Annotations: map[string]string{
			AnnotationMountPrefix + "c1": "/mnt/root",
			AnnotationMountPrefix + "c2": "/mnt/root",
		},
	}
	src := "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"

	// Duplicate mount destination within a single container is rejected.
	dupMountCtr := &api.Container{
		Name: "c1",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: src},
			{Destination: "/mnt/root", Source: src},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, dupMountCtr); err == nil {
		t.Fatal("expected rejection for duplicate rootdisk mount destination in same container")
	}

	// First container claims the rootdisk.
	c1 := &api.Container{
		Name:   "c1",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c1); err != nil {
		t.Fatalf("c1 CreateContainer: %v", err)
	}

	// Same container restarting is allowed.
	if _, _, err := p.CreateContainer(t.Context(), pod, c1); err != nil {
		t.Fatalf("c1 restart CreateContainer: %v", err)
	}

	// Second container claiming the same (rootSrc, subDir) in the same Pod is rejected.
	c2 := &api.Container{
		Name:   "c2",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c2); err == nil {
		t.Fatal("expected rejection when second container claims same rootdisk in same pod")
	}

	// After RemovePodSandbox, state is cleared.
	if err := p.RemovePodSandbox(t.Context(), pod); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c2); err != nil {
		t.Fatalf("c2 after RemovePodSandbox: %v", err)
	}
}
