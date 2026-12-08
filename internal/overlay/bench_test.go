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
		"kubectl.kubernetes.io/default-container": "workspace",
	}
	if optedIn {
		ann[AnnotationMountPrefix+"workspace"] = "/mnt/.overlay-rootdisk"
		ann[AnnotationShmSizePercentPrefix+"workspace"] = "50"
		ann[AnnotationBaseImagePrefix+"workspace"] = "ubuntu:24.04"
		ann[AnnotationBaseDigestPrefix+"workspace"] = "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	}
	pod := &api.PodSandbox{
		Id:          fmt.Sprintf("pod-%d", idx),
		Namespace:   "default",
		Name:        fmt.Sprintf("ws-%d", idx),
		Annotations: ann,
	}
	ctr := &api.Container{
		Id:    fmt.Sprintf("ctr-%d", idx),
		Name:  "workspace",
		Image: &api.Image{Name: "ubuntu:24.04", Digest: "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		Mounts: []*api.Mount{
			{Destination: "/proc", Source: "proc", Type: "proc"},
			{Destination: "/dev", Source: "tmpfs", Type: "tmpfs"},
			{Destination: "/dev/shm", Source: "/var/lib/kubelet/pods/u1/volumes/empty-dir/shm", Type: "bind"},
			{Destination: "/etc/hosts", Source: "/var/lib/kubelet/pods/u1/etc-hosts", Type: "bind"},
			{Destination: "/mnt/.overlay-rootdisk", Source: "/var/lib/kubelet/pods/u1/volumes/csi/pvc1/mount", Type: "bind"},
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
		"kubectl.kubernetes.io/default-container": "workspace",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cfg, err := ParseContainerConfig(ann, "workspace")
		if err != nil || cfg != nil {
			b.Fatalf("unexpected (%v, %v)", cfg, err)
		}
	}
}

func BenchmarkParseContainerConfig_OptedIn(b *testing.B) {
	ann := map[string]string{
		AnnotationMountPrefix + "workspace":          "/mnt/.overlay-rootdisk",
		AnnotationShmSizePercentPrefix + "workspace": "50",
		AnnotationBaseImagePrefix + "workspace":      "ubuntu:24.04",
		AnnotationBaseDigestPrefix + "workspace":     "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		cfg, err := ParseContainerConfig(ann, "workspace")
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

func BenchmarkMountInfo_10000Mounts(b *testing.B) {
	benchmarkDirectChildMountsFromReader(b, 10000)
}

func BenchmarkPolicyMatch_10000Namespaces(b *testing.B) {
	allowed := make([]string, 10000)
	for i := range allowed {
		allowed[i] = fmt.Sprintf("team-%05d", i)
	}
	prefixes := make([]string, 1000)
	for i := range prefixes {
		prefixes[i] = fmt.Sprintf("/mnt/disks/d%04d/", i)
	}
	pol := compilePolicy(Policy{AllowedNamespaces: allowed, AllowedRootdiskPrefixes: prefixes})
	allows := func(ns string) bool { _, ok := pol.allowedNS[ns]; return ok }
	src := "/mnt/disks/d0999/volumes/csi/pvc/mount"
	b.ReportAllocs()
	for b.Loop() {
		if !allows("team-09999") || allows("other") || !pol.allowsSource(src) || pol.allowsSource("/mnt/disks/d1000/x") {
			b.Fatal("unexpected policy result")
		}
	}
}

func BenchmarkMetricsWritePrometheus(b *testing.B) {
	m := NewMetrics("0.3.0")
	for range 100 {
		m.ObserveCreateContainer(MetricResultInjected, 250*time.Microsecond)
	}
	buf := make([]byte, 0, 4096)
	b.ReportAllocs()
	for b.Loop() {
		buf = m.AppendPrometheus(buf[:0])
	}
}

func TestCreateContainerNonAnnotatedZeroAllocs(t *testing.T) {
	p := &Plugin{HookPath: DefaultHookPath, Metrics: NewMetrics("0.3.0")}
	pod, ctr := makeBenchPodAndContainer(false, 0)
	ctx := t.Context()
	if _, _, err := p.CreateContainer(ctx, pod, ctr); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(1000, func() {
		_, _, _ = p.CreateContainer(ctx, pod, ctr)
	})
	if allocs != 0 {
		t.Fatalf("non-annotated CreateContainer allocates %.1f times per call, want 0", allocs)
	}
	m := NewMetrics("0.3.0")
	buf := m.AppendPrometheus(nil)
	if allocs := testing.AllocsPerRun(100, func() { buf = m.AppendPrometheus(buf[:0]) }); allocs != 0 {
		t.Fatalf("AppendPrometheus allocates %.1f times with a warm buffer, want 0", allocs)
	}
}

func FuzzParseContainerConfig(f *testing.F) {
	f.Add("/mnt/root", "50", "", "/tmp,/var/cache", "/opt/sdk", "ws-1", "true", "fail")
	f.Add("/mnt/root", "", "2Gi", "", "", "", "false", "reset")
	f.Add("relative", "101", "-1", ",,", "/mnt/root", "../x", "maybe", "bogus")
	f.Fuzz(func(t *testing.T, mount, pct, size, eph, lower, subdir, volatile, mismatch string) {
		ann := map[string]string{
			AnnotationMountPrefix + "app":            mount,
			AnnotationShmSizePercentPrefix + "app":   pct,
			AnnotationShmSizePrefix + "app":          size,
			AnnotationEphemeralPathsPrefix + "app":   eph,
			AnnotationLowerMountsPrefix + "app":      lower,
			AnnotationSubDirPrefix + "app":           subdir,
			AnnotationVolatilePrefix + "app":         volatile,
			AnnotationOnDigestMismatchPrefix + "app": mismatch,
		}
		cfg, err := ParseContainerConfig(ann, "app")
		if err != nil {
			return
		}
		if cfg == nil {
			t.Fatal("opted-in config returned nil without error")
		}
		if cfg.SubDir != "" {
			if err := ValidateSubDir(cfg.SubDir); err != nil {
				t.Fatalf("accepted invalid subdir %q: %v", cfg.SubDir, err)
			}
		}
		for _, p := range append(append([]string{cfg.MountPath}, cfg.EphemeralPaths...), cfg.LowerMounts...) {
			if HasControlChars(p) || !strings.HasPrefix(p, "/") {
				t.Fatalf("accepted invalid path %q", p)
			}
		}
		if cfg.ShmSizePercent < 0 || cfg.ShmSizePercent > 100 || cfg.ShmSizeBytes < 0 {
			t.Fatalf("accepted invalid shm size %+v", cfg)
		}
	})
}

func FuzzParseByteSize(f *testing.F) {
	for _, s := range []string{"2Gi", "1", "0", "512Mi", "1.5G", "9999999999999Ti", "-1", "1e3", ""} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		n, err := ParseByteSize(s)
		if err == nil && n < 0 {
			t.Fatalf("ParseByteSize(%q) = %d, want non-negative", s, n)
		}
	})
}

func FuzzDirectChildMountsFromReader(f *testing.F) {
	sample, _ := makeMountInfoSample(16)
	f.Add(sample)
	f.Add("100 22 0:50 / /r rw - overlay overlay rw\n101 100 0:51 / /r/a\\040b rw - tmpfs tmpfs rw\n")
	f.Add("garbage")
	rootfs := "/run/containerd/io.containerd.runtime.v2.task/k8s.io/abc/rootfs"
	f.Fuzz(func(t *testing.T, data string) {
		for _, root := range []string{rootfs, "/r"} {
			id, children, err := DirectChildMountsFromReader(strings.NewReader(data), root)
			if err != nil {
				continue
			}
			for _, c := range children {
				if c.ParentID != id || !strings.HasPrefix(c.Target, root+"/") || strings.IndexByte(c.Target, 0) >= 0 {
					t.Fatalf("invalid child %+v for rootfs id %d", c, id)
				}
			}
		}
	})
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
	delete(pod.Annotations, AnnotationShmSizePercentPrefix+"workspace")
	pod.Annotations[AnnotationShmSizePrefix+"workspace"] = "2Gi"
	pod.Annotations[AnnotationSubDirPrefix+"workspace"] = "ws-0"
	pod.Annotations[AnnotationResetGenerationPrefix+"workspace"] = "gen-1"
	pod.Annotations[AnnotationOnDigestMismatchPrefix+"workspace"] = "reset"
	pod.Annotations[AnnotationVolatilePrefix+"workspace"] = "true"
	pod.Annotations[AnnotationEphemeralPathsPrefix+"workspace"] = "/tmp,/var/cache"
	pod.Annotations[AnnotationLowerMountsPrefix+"workspace"] = "/opt/sdk"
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
