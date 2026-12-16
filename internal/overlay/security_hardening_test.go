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
	// Missing or whitespace podUID must fail closed (never fall back to <kubeletDir>/pods).
	for _, emptyUID := range []string{"", "   ", "\t"} {
		if err := ValidateKubeletPodVolumePath(
			"/var/lib/kubelet/pods/uid-1234/volumes/kubernetes.io~csi/pvc-1/mount",
			DefaultKubeletDir,
			emptyUID,
		); err == nil {
			t.Fatalf("expected error for empty podUID %q", emptyUID)
		}
	}

	// Enforcement remains active even when AllowedRootdiskPrefixes includes /var/lib/kubelet/pods/.
	p := &Plugin{
		Policy: Policy{
			KubeletDir:              DefaultKubeletDir,
			AllowedRootdiskPrefixes: []string{"/var/lib/kubelet/pods/", "/mnt/shared-layers/"},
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

	// Reject pod with missing UID when KubeletDir confinement applies.
	noUIDPod := &api.PodSandbox{
		Id:        "pod-nouid",
		Namespace: "default",
		Name:      "devbox-nouid",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app": "/mnt/root",
		},
	}
	goodCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/uid-1234/volumes/kubernetes.io~csi/pvc-1/mount"},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), noUIDPod, goodCtr); err == nil {
		t.Fatal("expected rejection when pod UID is empty")
	}

	// Reject volume belonging to another pod UID even with AllowedRootdiskPrefixes=/var/lib/kubelet/pods/.
	badCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/other-uid/volumes/kubernetes.io~csi/pvc/mount"},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, badCtr); err == nil {
		t.Fatal("expected rejection for volume belonging to another pod UID")
	}

	// Reject arbitrary host path outside AllowedRootdiskPrefixes.
	hostCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/srv/host-data"},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, hostCtr); err == nil {
		t.Fatal("expected rejection for host path outside allowed prefixes")
	}

	// Reject read-only Kubernetes volume plugins as rootdisk sources.
	for _, pluginName := range []string{
		"kubernetes.io~secret",
		"kubernetes.io~configmap",
		"kubernetes.io~projected",
		"kubernetes.io~downward-api",
	} {
		roPluginCtr := &api.Container{
			Name: "app",
			Mounts: []*api.Mount{
				{
					Destination: "/mnt/root",
					Source:      "/var/lib/kubelet/pods/uid-1234/volumes/" + pluginName + "/vol-1",
				},
			},
		}
		if _, _, err := p.CreateContainer(t.Context(), pod, roPluginCtr); err == nil {
			t.Fatalf("expected rejection for read-only volume plugin %q", pluginName)
		}
	}

	// Reject kubernetes.io~empty-dir when AllowEmptyDir is false.
	emptyDirCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{
				Destination: "/mnt/root",
				Source:      "/var/lib/kubelet/pods/uid-1234/volumes/kubernetes.io~empty-dir/cache-vol",
			},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, emptyDirCtr); err == nil {
		t.Fatal("expected rejection for kubernetes.io~empty-dir when AllowEmptyDir is false")
	}

	// Accept valid CSI volume under <kubeletDir>/pods/<uid>/volumes/ plus an external allowed lower-mount prefix.
	podWithLower := &api.PodSandbox{
		Id:        "pod-2",
		Uid:       "uid-1234",
		Namespace: "default",
		Name:      "devbox-2",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app":       "/mnt/root",
			AnnotationLowerMountsPrefix + "app": "/opt/sdk",
		},
	}
	withLowerCtr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/uid-1234/volumes/kubernetes.io~csi/pvc-1/mount"},
			{Destination: "/opt/sdk", Source: "/mnt/shared-layers/sdk-v1", Options: []string{"ro"}},
		},
	}
	adj, _, err := p.CreateContainer(t.Context(), podWithLower, withLowerCtr)
	if err != nil || adj == nil {
		t.Fatalf("expected valid pod volume and external lower-mount to succeed, got (%v, %v)", adj, err)
	}
}

func TestAllowEmptyDirFlagPropagated(t *testing.T) {
	p := &Plugin{
		Policy: Policy{
			KubeletDir:    DefaultKubeletDir,
			AllowEmptyDir: true,
		},
		Logger: discardLogger(),
	}
	pod := &api.PodSandbox{
		Id:        "pod-ed",
		Uid:       "u1",
		Namespace: "default",
		Name:      "ed",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app": "/mnt/root",
		},
	}
	ctr := &api.Container{
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/kubernetes.io~empty-dir/root"},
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

func TestResolveContainerImageDigestVerificationAndNormalization(t *testing.T) {
	const (
		dig1 = "sha256:1111111111111111111111111111111111111111111111111111111111111111"
		dig2 = "sha256:2222222222222222222222222222222222222222222222222222222222222222"
	)

	// Fail closed when both runtime digest and cfg.BaseDigest are present and differ.
	mismatchCfg := &ContainerConfig{
		BaseImage:  "expected/image:v1",
		BaseDigest: dig1,
	}
	ctr := &api.Container{
		Name: "app",
		Image: &api.Image{
			Name:   "real/image:v1@" + dig2,
			Digest: dig2,
		},
	}
	if _, _, err := resolveContainerImage(mismatchCfg, ctr); err == nil {
		t.Fatal("expected fail-closed error when runtime digest differs from base-digest annotation")
	}

	// Succeeds and strips @sha256:... from imageRef when runtime digest matches base-digest (or base-digest is omitted).
	for _, cfg := range []*ContainerConfig{
		{BaseImage: "alias/image:v1", BaseDigest: dig2},
		{},
	} {
		ref, dig, err := resolveContainerImage(cfg, ctr)
		if err != nil {
			t.Fatalf("resolveContainerImage: %v", err)
		}
		if ref != "real/image:v1" {
			t.Fatalf("imageRef = %q, want @sha256:... stripped to real/image:v1", ref)
		}
		if dig != dig2 {
			t.Fatalf("imageDigest = %q, want %q", dig, dig2)
		}
	}

	// Falls back to annotation when CRI image is nil, normalizing @sha256:... on BaseImage.
	fallbackCfg := &ContainerConfig{
		BaseImage:  "fallback/image:v1@" + dig1,
		BaseDigest: dig1,
	}
	ref2, dig2Val, err := resolveContainerImage(fallbackCfg, &api.Container{Name: "app"})
	if err != nil {
		t.Fatalf("resolveContainerImage fallback: %v", err)
	}
	if ref2 != "fallback/image:v1" || dig2Val != dig1 {
		t.Fatalf("fallback got (%q, %q), want (fallback/image:v1, %q)", ref2, dig2Val, dig1)
	}
}

func TestDuplicatePodRootDiskLifecycleAndSynchronize(t *testing.T) {
	p := &Plugin{Logger: discardLogger()}
	mask, err := p.Configure(t.Context(), "", "containerd", "2.1.0")
	if err != nil {
		t.Fatalf("Configure: %v", err)
	}
	wantMask, err := api.ParseEventMask("CreateContainer,StopContainer,RemoveContainer,RemovePodSandbox")
	if err != nil || mask != wantMask {
		t.Fatalf("Configure mask = %v, want %v (err=%v)", mask, wantMask, err)
	}

	pod := &api.PodSandbox{
		Id:        "pod-dup",
		Namespace: "default",
		Name:      "dup",
		Annotations: map[string]string{
			AnnotationMountPrefix + "bad": "/mnt/root",
			AnnotationLowerMountsPrefix + "bad": "/opt/missing",
			AnnotationMountPrefix + "c1":  "/mnt/root",
			AnnotationMountPrefix + "c2":  "/mnt/root",
		},
	}
	src := "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"

	// A rejected CreateContainer (missing lower-mount) must not leak a rootdisk claim.
	badCtr := &api.Container{
		Id:     "ctr-bad",
		Name:   "bad",
		Mounts: []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, badCtr); err == nil {
		t.Fatal("expected rejection for missing lower-mount")
	}

	// Duplicate mount destination within a single container is rejected.
	dupMountCtr := &api.Container{
		Id:   "ctr-dup",
		Name: "c1",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: src},
			{Destination: "/mnt/root", Source: src},
		},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, dupMountCtr); err == nil {
		t.Fatal("expected rejection for duplicate rootdisk mount destination in same container")
	}

	// First container (e.g. initContainer) claims the rootdisk.
	c1 := &api.Container{
		Id:           "ctr-c1-1",
		PodSandboxId: pod.Id,
		Name:         "c1",
		Mounts:       []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	adj1, _, err := p.CreateContainer(t.Context(), pod, c1)
	if err != nil {
		t.Fatalf("c1 CreateContainer: %v", err)
	}

	// Second container claiming the same (rootSrc, subDir) concurrently is rejected.
	c2 := &api.Container{
		Id:           "ctr-c2-1",
		PodSandboxId: pod.Id,
		Name:         "c2",
		Mounts:       []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c2); err == nil {
		t.Fatal("expected rejection when second container claims same rootdisk concurrently")
	}

	// Once c1 stops (initContainer completes), c2 can sequentially claim the rootdisk.
	if _, err := p.StopContainer(t.Context(), pod, c1); err != nil {
		t.Fatalf("StopContainer(c1): %v", err)
	}
	adj2, _, err := p.CreateContainer(t.Context(), pod, c2)
	if err != nil {
		t.Fatalf("c2 after c1 StopContainer: %v", err)
	}

	// Delayed RemoveContainer for exited c1 must NOT release c2's active claim.
	if err := p.RemoveContainer(t.Context(), pod, c1); err != nil {
		t.Fatalf("RemoveContainer(c1): %v", err)
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c1); err == nil {
		t.Fatal("expected c2's active claim to remain intact after delayed RemoveContainer(c1)")
	}

	// Same container restarting with a new container ID updates the claim ID so
	// delayed RemoveContainer of the previous attempt does not evict the new one.
	c2Attempt2 := &api.Container{
		Id:           "ctr-c2-2",
		PodSandboxId: pod.Id,
		Name:         "c2",
		Mounts:       []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c2Attempt2); err != nil {
		t.Fatalf("c2 restart CreateContainer: %v", err)
	}
	if err := p.RemoveContainer(t.Context(), pod, c2); err != nil {
		t.Fatalf("RemoveContainer(c2 old attempt): %v", err)
	}
	if _, _, err := p.CreateContainer(t.Context(), pod, c1); err == nil {
		t.Fatal("expected c2 attempt-2 claim to survive RemoveContainer of attempt-1")
	}

	// Synchronize clears stale pods and rebuilds claims from live non-stopped
	// containers (including post-adjustment containers whose mount was removed
	// and recorded in Hooks.CreateContainer).
	stalePod := &api.PodSandbox{
		Id:          "pod-stale",
		Namespace:   "default",
		Name:        "stale",
		Annotations: map[string]string{AnnotationMountPrefix + "app": "/mnt/root"},
	}
	staleCtr := &api.Container{
		Id:           "ctr-stale",
		PodSandboxId: stalePod.Id,
		Name:         "app",
		Mounts:       []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	if _, _, err := p.CreateContainer(t.Context(), stalePod, staleCtr); err != nil {
		t.Fatalf("stalePod CreateContainer: %v", err)
	}

	freshPlugin := &Plugin{Logger: discardLogger()}
	livePostAdjustC2 := &api.Container{
		Id:           "ctr-c2-2",
		PodSandboxId: pod.Id,
		Name:         "c2",
		State:        api.ContainerState_CONTAINER_RUNNING,
		Hooks:        adj2.GetHooks(), // mount already stripped from Mounts, hook carries --rootdisk
	}
	stoppedC1 := &api.Container{
		Id:           "ctr-c1-1",
		PodSandboxId: pod.Id,
		Name:         "c1",
		State:        api.ContainerState_CONTAINER_STOPPED,
		Hooks:        adj1.GetHooks(),
	}
	if _, err := freshPlugin.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{stoppedC1, livePostAdjustC2}); err != nil {
		t.Fatalf("Synchronize: %v", err)
	}
	// Rebuilt state blocks c1 from stealing c2's active rootdisk after DaemonSet restart.
	if _, _, err := freshPlugin.CreateContainer(t.Context(), pod, c1); err == nil {
		t.Fatal("expected Synchronize to rebuild active c2 claim and block concurrent c1")
	}
	// Stale pod not present in Synchronize snapshot was cleared on p when resynchronized.
	if _, err := p.Synchronize(t.Context(), []*api.PodSandbox{pod}, []*api.Container{livePostAdjustC2}); err != nil {
		t.Fatalf("p.Synchronize: %v", err)
	}
	staleAlt := &api.Container{
		Id:           "ctr-stale-other",
		PodSandboxId: stalePod.Id,
		Name:         "other",
		Mounts:       []*api.Mount{{Destination: "/mnt/root", Source: src}},
	}
	stalePod.Annotations[AnnotationMountPrefix+"other"] = "/mnt/root"
	if _, _, err := p.CreateContainer(t.Context(), stalePod, staleAlt); err != nil {
		t.Fatalf("expected stalePod claim to be cleared by Synchronize, got: %v", err)
	}

	// RemovePodSandbox clears remaining pod state.
	if err := freshPlugin.RemovePodSandbox(t.Context(), pod); err != nil {
		t.Fatalf("RemovePodSandbox: %v", err)
	}
	if _, _, err := freshPlugin.CreateContainer(t.Context(), pod, c1); err != nil {
		t.Fatalf("c1 after RemovePodSandbox: %v", err)
	}
}

func TestEphemeralPathsRequeuesChildSubmounts(t *testing.T) {
	p := &Plugin{Logger: discardLogger()}
	pod := &api.PodSandbox{
		Id:        "pod-eph",
		Namespace: "default",
		Name:      "eph",
		Annotations: map[string]string{
			AnnotationMountPrefix + "app":          "/mnt/root",
			AnnotationEphemeralPathsPrefix + "app": "/run,/tmp",
		},
	}
	ctr := &api.Container{
		Id:   "ctr-eph",
		Name: "app",
		Mounts: []*api.Mount{
			{Destination: "/mnt/root", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount"},
			{Destination: "/etc/hosts", Source: "/var/lib/kubelet/pods/u1/etc-hosts", Type: "bind", Options: []string{"rbind"}},
			{Destination: "/var/run/secrets/kubernetes.io/serviceaccount", Source: "/var/lib/kubelet/pods/u1/volumes/kubernetes.io~projected/sa", Type: "bind", Options: []string{"rbind", "ro"}},
			{Destination: "/run/app/sock", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/sock", Type: "bind", Options: []string{"rbind"}},
			{Destination: "/tmp/sub-1", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/sub1", Type: "bind", Options: []string{"rbind"}},
			{Destination: "/tmp/sub-2", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/sub2", Type: "bind", Options: []string{"rbind", "ro"}},
		},
	}

	adj, _, err := p.CreateContainer(t.Context(), pod, ctr)
	if err != nil {
		t.Fatalf("CreateContainer: %v", err)
	}

	var ops []string
	for _, m := range adj.GetMounts() {
		if dst, removed := m.IsMarkedForRemoval(); removed {
			ops = append(ops, "rm:"+dst)
		} else {
			ops = append(ops, "add:"+m.GetType()+":"+m.GetDestination())
		}
	}
	want := []string{
		"rm:/mnt/root",
		"add:tmpfs:/run",
		"rm:/var/run/secrets/kubernetes.io/serviceaccount",
		"add:bind:/var/run/secrets/kubernetes.io/serviceaccount",
		"rm:/run/app/sock",
		"add:bind:/run/app/sock",
		"add:tmpfs:/tmp",
		"rm:/tmp/sub-1",
		"add:bind:/tmp/sub-1",
		"rm:/tmp/sub-2",
		"add:bind:/tmp/sub-2",
	}
	if !slices.Equal(ops, want) {
		t.Fatalf("mount adjustments =\n  %v\nwant:\n  %v", ops, want)
	}
}
