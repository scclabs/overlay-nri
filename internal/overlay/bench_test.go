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
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/containerd/nri/pkg/api"
)

func makeBenchPodAndContainer(optedIn bool, idx int) (*api.PodSandbox, *api.Container) {
	ann := map[string]string{
		"prometheus.io/scrape":                    "true",
		"prometheus.io/port":                      "9090",
		"kubectl.kubernetes.io/default-container": "devbox",
	}
	if optedIn {
		ann[AnnotationMountPrefix+"devbox"] = "/mnt/.devbox-rootdisk"
		ann[AnnotationShmSizePercentPrefix+"devbox"] = "50"
		ann[AnnotationBaseImagePrefix+"devbox"] = "ubuntu:24.04"
		ann[AnnotationBaseDigestPrefix+"devbox"] = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	}
	pod := &api.PodSandbox{
		Id:          fmt.Sprintf("pod-%d", idx),
		Namespace:   "default",
		Name:        fmt.Sprintf("devbox-%d", idx),
		Annotations: ann,
	}
	ctr := &api.Container{
		Id:    fmt.Sprintf("ctr-%d", idx),
		Name:  "devbox",
		Image: &api.Image{Name: "ubuntu:24.04", Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		Mounts: []*api.Mount{
			{Destination: "/proc", Source: "proc", Type: "proc"},
			{Destination: "/dev", Source: "tmpfs", Type: "tmpfs"},
			{Destination: "/dev/shm", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/shm", Type: "bind"},
			{Destination: "/etc/hosts", Source: "/var/lib/kubelet/pods/u1/etc-hosts", Type: "bind"},
			{Destination: "/mnt/.devbox-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount", Type: "bind"},
		},
		Linux: &api.LinuxContainer{
			Resources: &api.LinuxResources{
				Memory: &api.LinuxMemory{
					Limit: api.Int64(16 << 30),
				},
			},
		},
	}
	return pod, ctr
}

func benchmarkCreateContainerBatch(b *testing.B, optedIn bool, batchSize int) {
	p := &Plugin{HookPath: DefaultHookPath}
	pods := make([]*api.PodSandbox, batchSize)
	ctrs := make([]*api.Container, batchSize)
	for i := range batchSize {
		pods[i], ctrs[i] = makeBenchPodAndContainer(optedIn, i)
	}
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		for i := range batchSize {
			if _, _, err := p.CreateContainer(ctx, pods[i], ctrs[i]); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkCreateContainer_NonAnnotated_100(b *testing.B) {
	benchmarkCreateContainerBatch(b, false, 100)
}

func BenchmarkCreateContainer_NonAnnotated_10000(b *testing.B) {
	benchmarkCreateContainerBatch(b, false, 10000)
}

func BenchmarkCreateContainer_OptedIn_100(b *testing.B) {
	benchmarkCreateContainerBatch(b, true, 100)
}

func BenchmarkCreateContainer_OptedIn_10000(b *testing.B) {
	benchmarkCreateContainerBatch(b, true, 10000)
}

func BenchmarkParseContainerConfig_NonOptedIn(b *testing.B) {
	ann := map[string]string{
		"prometheus.io/scrape":                    "true",
		"prometheus.io/port":                      "9090",
		"kubectl.kubernetes.io/default-container": "devbox",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cfg, err := ParseContainerConfig(ann, "devbox")
		if err != nil || cfg != nil {
			b.Fatalf("unexpected (%v, %v)", cfg, err)
		}
	}
}

func BenchmarkParseContainerConfig_OptedIn(b *testing.B) {
	ann := map[string]string{
		AnnotationMountPrefix + "devbox":          "/mnt/.devbox-rootdisk",
		AnnotationShmSizePercentPrefix + "devbox": "50",
		AnnotationBaseImagePrefix + "devbox":      "ubuntu:24.04",
		AnnotationBaseDigestPrefix + "devbox":     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cfg, err := ParseContainerConfig(ann, "devbox")
		if err != nil || cfg == nil {
			b.Fatalf("unexpected (%v, %v)", cfg, err)
		}
	}
}

func makeMountInfoSample(totalMounts int) (string, string) {
	var sb strings.Builder
	rootfs := "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs"
	sb.WriteString("22 1 0:21 / /run rw,nosuid - tmpfs tmpfs rw\n")
	sb.WriteString("100 22 0:50 / " + rootfs + " rw - overlay overlay rw\n")
	sb.WriteString("101 100 0:51 / " + rootfs + "/proc rw - proc proc rw\n")
	sb.WriteString("102 101 0:52 / " + rootfs + "/proc/driver/nvidia ro - bind bind ro\n")
	sb.WriteString("103 100 0:53 / " + rootfs + "/dev rw - tmpfs tmpfs rw\n")
	sb.WriteString("104 103 0:54 / " + rootfs + "/dev/shm rw - tmpfs tmpfs rw\n")
	sb.WriteString("105 100 8:1 /etc/hosts " + rootfs + "/etc/hosts rw - ext4 /dev/sda1 rw\n")
	sb.WriteString("106 100 8:1 /usr/bin/nvidia-smi " + rootfs + "/usr/bin/nvidia-smi ro - ext4 /dev/sda1 ro\n")
	for i := 8; i < totalMounts; i++ {
		fmt.Fprintf(&sb, "%d 22 0:50 / /var/lib/kubelet/pods/pod-%d/volumes/kubernetes.io~projected/kube-api-access-%d rw,relatime - tmpfs tmpfs rw\n",
			200+i, i, i)
	}
	return sb.String(), rootfs
}

func benchmarkMountInfo(b *testing.B, totalMounts int) {
	sample, rootfs := makeMountInfoSample(totalMounts)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		entries, err := ParseMountInfo(strings.NewReader(sample))
		if err != nil {
			b.Fatal(err)
		}
		_, children, err := DirectChildMounts(entries, rootfs)
		if err != nil {
			b.Fatal(err)
		}
		if len(children) != 4 {
			b.Fatalf("got %d children, want 4", len(children))
		}
	}
}

func BenchmarkMountInfoAndDirectChildren_100(b *testing.B) {
	benchmarkMountInfo(b, 100)
}

func BenchmarkMountInfoAndDirectChildren_1000(b *testing.B) {
	benchmarkMountInfo(b, 1000)
}

func benchmarkDirectChildMountsFromReader(b *testing.B, totalMounts int) {
	sample, rootfs := makeMountInfoSample(totalMounts)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, children, err := DirectChildMountsFromReader(strings.NewReader(sample), rootfs)
		if err != nil {
			b.Fatal(err)
		}
		if len(children) != 4 {
			b.Fatalf("got %d children, want 4", len(children))
		}
	}
}

func BenchmarkDirectChildMountsFromReader_100(b *testing.B) {
	benchmarkDirectChildMountsFromReader(b, 100)
}

func BenchmarkDirectChildMountsFromReader_1000(b *testing.B) {
	benchmarkDirectChildMountsFromReader(b, 1000)
}

func BenchmarkCreateContainer_NonAnnotated_WithMetrics(b *testing.B) {
	p := &Plugin{HookPath: DefaultHookPath, Metrics: NewMetrics("0.2.0")}
	pod, ctr := makeBenchPodAndContainer(false, 0)
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := p.CreateContainer(ctx, pod, ctr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCreateContainer_OptedIn_V2(b *testing.B) {
	p := &Plugin{
		HookPath:        DefaultHookPath,
		HookTimeout:     30 * time.Second,
		InjectStatusEnv: true,
		Policy: Policy{
			AllowedRootdiskPrefixes: []string{"/var/lib/kubelet/pods/"},
			AllowedNamespaces:       []string{"default"},
		},
		Metrics: NewMetrics("0.2.0"),
	}
	pod, ctr := makeBenchPodAndContainer(true, 0)
	delete(pod.Annotations, AnnotationShmSizePercentPrefix+"devbox")
	pod.Annotations[AnnotationShmSizePrefix+"devbox"] = "2Gi"
	pod.Annotations[AnnotationSubDirPrefix+"devbox"] = "ws-0"
	pod.Annotations[AnnotationResetGenerationPrefix+"devbox"] = "gen-1"
	pod.Annotations[AnnotationOnDigestMismatchPrefix+"devbox"] = "reset"
	pod.Annotations[AnnotationVolatilePrefix+"devbox"] = "true"
	pod.Annotations[AnnotationEphemeralPathsPrefix+"devbox"] = "/tmp,/var/cache"
	pod.Annotations[AnnotationLowerMountsPrefix+"devbox"] = "/opt/sdk"
	ctr.Mounts = append(ctr.Mounts, &api.Mount{
		Destination: "/opt/sdk",
		Source:      "/var/lib/kubelet/pods/u1/volumes/csi/sdk/mount",
		Type:        "bind",
		Options:     []string{"ro"},
	})
	ctx := b.Context()
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, _, err := p.CreateContainer(ctx, pod, ctr); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkParseByteSize(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		sz, err := ParseByteSize("2Gi")
		if err != nil || sz != 2<<30 {
			b.Fatalf("got (%d, %v)", sz, err)
		}
	}
}

func BenchmarkMetrics_ObserveCreateContainer(b *testing.B) {
	m := NewMetrics("0.2.0")
	b.ReportAllocs()
	for b.Loop() {
		m.ObserveCreateContainer(MetricResultInjected, 250*time.Microsecond)
	}
}
