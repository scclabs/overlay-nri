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
	"context"
	"fmt"
	"log/slog"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/containerd/nri/pkg/api"
)

// Policy restricts which Pods and host rootdisk paths may opt in to overlay-nri.
type Policy struct {
	AllowedRootdiskPrefixes []string
	AllowedNamespaces       []string
	ExcludedNamespaces      []string
	// KubeletDir, when non-empty and AllowedRootdiskPrefixes is empty, restricts
	// volume sources to <KubeletDir>/pods/<podUID>/volumes/.
	KubeletDir string
	// AllowEmptyDir permits rootdisks backed by the host root filesystem
	// (e.g. emptyDir on /). Disabled by default for host isolation.
	AllowEmptyDir bool
}

// compiledPolicy is the immutable O(1) lookup form of Policy.
type compiledPolicy struct {
	allowedNS  map[string]struct{}
	excludedNS map[string]struct{}
	prefixes   map[string]struct{}
	anyPrefix  bool // "/" allows every absolute source
}

func compilePolicy(pol Policy) compiledPolicy {
	var c compiledPolicy
	if len(pol.AllowedNamespaces) > 0 {
		c.allowedNS = make(map[string]struct{}, len(pol.AllowedNamespaces))
		for _, ns := range pol.AllowedNamespaces {
			c.allowedNS[strings.TrimSpace(ns)] = struct{}{}
		}
	}
	if len(pol.ExcludedNamespaces) > 0 {
		c.excludedNS = make(map[string]struct{}, len(pol.ExcludedNamespaces))
		for _, ns := range pol.ExcludedNamespaces {
			c.excludedNS[strings.TrimSpace(ns)] = struct{}{}
		}
	}
	if len(pol.AllowedRootdiskPrefixes) > 0 {
		c.prefixes = make(map[string]struct{}, len(pol.AllowedRootdiskPrefixes))
		for _, pfx := range pol.AllowedRootdiskPrefixes {
			pfx = strings.TrimSpace(pfx)
			if pfx == "" || pfx[0] != '/' {
				continue
			}
			clean := path.Clean(pfx)
			if clean == "/" {
				c.anyPrefix = true
			}
			c.prefixes[clean] = struct{}{}
		}
	}
	return c
}

// allowsSource checks src (a clean absolute path) against the prefix set by
// walking its O(depth) ancestors instead of scanning every prefix.
func (c *compiledPolicy) allowsSource(src string) bool {
	if c.prefixes == nil || c.anyPrefix {
		return true
	}
	for cur := src; len(cur) > 1; {
		if _, ok := c.prefixes[cur]; ok {
			return true
		}
		idx := strings.LastIndexByte(cur, '/')
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
	}
	return false
}

// Plugin implements the stateless containerd NRI CreateContainer plugin.
// It performs zero disk I/O inside CreateContainer so it always completes well
// below containerd's plugin request timeout; disk metadata validation, reset,
// and OverlayFS assembly run inside the injected OCI CreateContainer hook.
//
// Exported fields must not be modified after the first CreateContainer call.
type Plugin struct {
	// AnnotationPrefix overrides DefaultAnnotationPrefix when non-empty.
	AnnotationPrefix string
	// HookPath overrides DefaultHookPath when non-empty.
	HookPath string
	// HookTimeout is rounded up to whole seconds; zero injects no timeout.
	HookTimeout     time.Duration
	InjectStatusEnv bool
	Policy          Policy
	Metrics         *Metrics
	// Logger defaults to slog.Default() when nil.
	Logger *slog.Logger

	initOnce sync.Once
	initErr  error
	prefix   string
	hookBin  string
	hookTO   int // seconds; 0 means no timeout
	budget   time.Duration
	policy   compiledPolicy

	podMountsMu sync.Mutex
	podMounts   map[string]map[string]string
}

func (p *Plugin) init() error {
	p.initOnce.Do(func() {
		p.prefix = p.AnnotationPrefix
		if p.prefix == "" {
			p.prefix = DefaultAnnotationPrefix
		}
		if err := ValidateAnnotationPrefix(p.prefix); err != nil {
			p.initErr = fmt.Errorf("overlay-nri: %w", err)
			return
		}
		p.hookBin = p.HookPath
		if p.hookBin == "" {
			p.hookBin = DefaultHookPath
		}
		if err := validateHostPath(p.hookBin); err != nil {
			p.initErr = fmt.Errorf("overlay-nri: invalid hook path %q: %w", p.hookBin, err)
			return
		}
		if p.HookTimeout < 0 || p.HookTimeout > MaxHookTimeout {
			p.initErr = fmt.Errorf("overlay-nri: hook timeout %s out of range [0, %s]", p.HookTimeout, MaxHookTimeout)
			return
		}
		p.budget = DefaultCleanupBudget
		if p.HookTimeout > 0 {
			p.hookTO = int((p.HookTimeout + time.Second - 1) / time.Second)
			// Half of the effective (rounded) timeout, so it is always > 0.
			if half := time.Duration(p.hookTO) * time.Second / 2; half < p.budget {
				p.budget = half
			}
		}
		p.policy = compilePolicy(p.Policy)
	})
	return p.initErr
}

func (p *Plugin) logger() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}

func (p *Plugin) observeMetric(result string, start time.Time) {
	if p.Metrics != nil {
		p.Metrics.ObserveCreateContainer(result, time.Since(start))
	}
}

// Configure subscribes to CreateContainer and RemovePodSandbox events.
func (p *Plugin) Configure(_ context.Context, _, runtimeName, runtimeVersion string) (api.EventMask, error) {
	if err := p.init(); err != nil {
		return 0, err
	}
	p.logger().Info("Configured NRI plugin", "runtime", runtimeName, "version", runtimeVersion)
	return api.ParseEventMask("CreateContainer,RemovePodSandbox")
}

// RemovePodSandbox releases per-pod rootdisk tracking state when a sandbox is removed.
func (p *Plugin) RemovePodSandbox(_ context.Context, pod *api.PodSandbox) error {
	if pod == nil || pod.GetId() == "" {
		return nil
	}
	p.podMountsMu.Lock()
	delete(p.podMounts, pod.GetId())
	p.podMountsMu.Unlock()
	return nil
}

// CreateContainer intercepts containers opted in via <prefix>mount.<c>, removes
// the raw rootdisk and lower volume mounts from the container's mount table,
// optionally adds ephemeral tmpfs mounts, and injects the OCI CreateContainer
// hook that assembles the userxattr OverlayFS.
func (p *Plugin) CreateContainer(
	_ context.Context, pod *api.PodSandbox, ctr *api.Container,
) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	if pod == nil || ctr == nil {
		return nil, nil, nil
	}
	if err := p.init(); err != nil {
		return nil, nil, err
	}
	var start time.Time
	if p.Metrics != nil {
		start = time.Now()
	}
	adjust, err := p.createContainer(pod, ctr)
	switch {
	case err != nil:
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, err
	case adjust == nil:
		p.observeMetric(MetricResultPassthrough, start)
	default:
		p.observeMetric(MetricResultInjected, start)
	}
	return adjust, nil, nil
}

func (p *Plugin) createContainer(pod *api.PodSandbox, ctr *api.Container) (*api.ContainerAdjustment, error) {
	cfg, ok, err := parseContainerConfig(pod.GetAnnotations(), p.prefix, ctr.GetName())
	if !ok || err != nil {
		return nil, err
	}
	ns, podName, ctrName := pod.GetNamespace(), pod.GetName(), ctr.GetName()
	reject := func(format string, args ...any) error {
		return fmt.Errorf("overlay-nri: pod %s/%s container %q: %s", ns, podName, ctrName, fmt.Sprintf(format, args...))
	}
	if _, excluded := p.policy.excludedNS[ns]; excluded {
		return nil, reject("namespace %q is excluded by policy", ns)
	}
	if p.policy.allowedNS != nil {
		if _, allowed := p.policy.allowedNS[ns]; !allowed {
			return nil, reject("namespace %q is not in allowed namespaces", ns)
		}
	}

	// Single pass over the container mount table.
	mounts := ctr.GetMounts()
	var rootMount *api.Mount
	var lowerMounts [maxLowerMounts]*api.Mount
	for _, m := range mounts {
		dst := m.GetDestination()
		if dst == "" {
			continue
		}
		dst = cleanAbsPath(dst)
		if dst == cfg.MountPath {
			if rootMount != nil {
				return nil, reject("duplicate volume mount at rootdisk destination %q", cfg.MountPath)
			}
			rootMount = m
			continue
		}
		if i := slices.Index(cfg.LowerMounts, dst); i >= 0 {
			if lowerMounts[i] != nil {
				return nil, reject("duplicate volume mount at lower-mount destination %q", dst)
			}
			lowerMounts[i] = m
		}
	}
	if rootMount == nil {
		return nil, reject("requests mount %q, but no matching volume mount was found", cfg.MountPath)
	}
	rootSrc, err := p.checkSource(pod, rootMount, "rootdisk")
	if err != nil {
		return nil, reject("%v", err)
	}
	if slices.Contains(rootMount.GetOptions(), "ro") {
		return nil, reject("mount %q is read-only; rootdisk must be writable", cfg.MountPath)
	}
	if err := p.claimPodRootDisk(pod.GetId(), ctrName, rootSrc, cfg.SubDir); err != nil {
		return nil, reject("%v", err)
	}

	lowerDirs := make([]string, len(cfg.LowerMounts))
	for i, dst := range cfg.LowerMounts {
		if lowerMounts[i] == nil {
			return nil, reject("requests lower-mount %q, but no matching volume mount was found", dst)
		}
		src, err := p.checkSource(pod, lowerMounts[i], "lower-mount")
		if err != nil {
			return nil, reject("%v", err)
		}
		if src == rootSrc || isPathWithin(src, rootSrc) || isPathWithin(rootSrc, src) {
			return nil, reject("lower-mount %q source %q overlaps rootdisk source %q", dst, src, rootSrc)
		}
		for j, prev := range lowerDirs[:i] {
			if src == prev {
				return nil, reject("lower-mounts %q and %q share source %q", cfg.LowerMounts[j], dst, src)
			}
		}
		lowerDirs[i] = src
	}

	imageRef, imageDigest, err := resolveContainerImage(&cfg, ctr)
	if err != nil {
		return nil, reject("invalid image metadata: %v", err)
	}

	shmBytes := cfg.ShmSizeBytes
	if shmBytes <= 0 && cfg.ShmSizePercent > 0 {
		if shmBytes = computeShmBytes(cfg.ShmSizePercent, ctr); shmBytes == 0 {
			p.logger().Warn("Skipping /dev/shm resize due to missing container memory limit",
				"pod", ns+"/"+podName, "container", ctrName, "shmSizePercent", cfg.ShmSizePercent)
		}
	}

	args := make([]string, 0, 12+len(lowerDirs))
	args = append(args, p.hookBin, "--oci-hook", "--rootdisk="+rootSrc)
	if cfg.SubDir != "" {
		args = append(args, "--subdir="+cfg.SubDir)
	}
	for _, dir := range lowerDirs {
		args = append(args, "--lower-dir="+dir)
	}
	if imageRef != "" {
		args = append(args, "--image="+imageRef)
	}
	if imageDigest != "" {
		args = append(args, "--digest="+imageDigest)
	}
	if cfg.Reset {
		args = append(args, "--reset")
	}
	if cfg.ResetGeneration != "" {
		args = append(args, "--reset-generation="+cfg.ResetGeneration)
	}
	if cfg.OnDigestMismatch != DigestMismatchFail {
		args = append(args, "--on-digest-mismatch="+cfg.OnDigestMismatch)
	}
	if cfg.Volatile {
		args = append(args, "--volatile")
	}
	if p.Policy.AllowEmptyDir {
		args = append(args, "--allow-emptydir")
	}
	if shmBytes > 0 {
		args = append(args, "--shm-bytes="+strconv.FormatInt(shmBytes, 10))
	}
	if p.budget != DefaultCleanupBudget {
		args = append(args, "--cleanup-budget="+p.budget.String())
	}

	adjust := &api.ContainerAdjustment{}
	adjust.RemoveMount(rootMount.GetDestination())
	for _, m := range lowerMounts[:len(cfg.LowerMounts)] {
		adjust.RemoveMount(m.GetDestination())
	}
	for _, ep := range cfg.EphemeralPaths {
		if existing := findMount(mounts, ep); existing != nil {
			p.logger().Info("Skipping ephemeral path already mounted in container",
				"pod", ns+"/"+podName, "container", ctrName, "path", ep)
			continue
		}
		adjust.AddMount(&api.Mount{
			Destination: ep,
			Type:        "tmpfs",
			Source:      "tmpfs",
			Options:     []string{"rw", "nosuid", "nodev", "relatime"},
		})
	}
	hook := &api.Hook{Path: p.hookBin, Args: args, Env: []string{HookEnvPath}}
	if p.hookTO > 0 {
		hook.Timeout = api.Int(p.hookTO)
	}
	adjust.AddHooks(&api.Hooks{CreateContainer: []*api.Hook{hook}})
	if p.InjectStatusEnv {
		adjust.AddEnv("OVERLAY_NRI_ACTIVE", "1")
	}

	if l := p.logger(); l.Enabled(context.Background(), slog.LevelInfo) {
		l.Info("Injected overlay hook",
			"pod", ns+"/"+podName, "container", ctrName, "rootdisk", rootSrc,
			"subdir", cfg.SubDir, "lowerDirs", len(lowerDirs), "reset", cfg.Reset,
			"resetGeneration", cfg.ResetGeneration, "volatile", cfg.Volatile)
	}
	return adjust, nil
}

// claimPodRootDisk ensures two different containers in the same Pod cannot
// mount the same (rootSrc, subDir) overlay target concurrently.
func (p *Plugin) claimPodRootDisk(podID, ctrName, rootSrc, subDir string) error {
	if podID == "" {
		return nil
	}
	key := rootSrc + "\x00" + subDir
	p.podMountsMu.Lock()
	defer p.podMountsMu.Unlock()
	if p.podMounts == nil {
		p.podMounts = make(map[string]map[string]string)
	}
	claims := p.podMounts[podID]
	if claims == nil {
		claims = make(map[string]string)
		p.podMounts[podID] = claims
	}
	if existing, ok := claims[key]; ok && existing != ctrName {
		return fmt.Errorf("rootdisk %q (subdir %q) is already mounted by container %q in the same pod", rootSrc, subDir, existing)
	}
	claims[key] = ctrName
	return nil
}

// checkSource validates a host mount source against rootdisk path rules and
// the allowed prefix / kubelet volume policy, returning its clean form.
func (p *Plugin) checkSource(pod *api.PodSandbox, m *api.Mount, kind string) (string, error) {
	raw := m.GetSource()
	src := strings.TrimSpace(raw)
	if err := validateRootDiskHostPath(src); err != nil {
		return "", fmt.Errorf("invalid %s source %q: %w", kind, raw, err)
	}
	src = cleanAbsPath(src)
	if !p.policy.allowsSource(src) {
		return "", fmt.Errorf("%s source %q is not under allowed rootdisk prefixes", kind, src)
	}
	if p.Policy.KubeletDir != "" && len(p.Policy.AllowedRootdiskPrefixes) == 0 {
		if err := ValidateKubeletPodVolumePath(src, p.Policy.KubeletDir, pod.GetUid()); err != nil {
			return "", fmt.Errorf("%s %w", kind, err)
		}
	}
	return src, nil
}

func findMount(mounts []*api.Mount, target string) *api.Mount {
	for _, m := range mounts {
		if dst := m.GetDestination(); dst != "" && cleanAbsPath(dst) == target {
			return m
		}
	}
	return nil
}

// resolveContainerImage picks the base image reference and immutable digest,
// preferring runtime-provided CRI metadata (ctr.GetImage() and CRI/CRI-O
// annotations) over Pod annotations so untrusted Pod annotations cannot spoof
// a pinned digest when the container runtime supplies the real image digest.
func resolveContainerImage(cfg *ContainerConfig, ctr *api.Container) (imageRef, imageDigest string, err error) {
	if img := ctr.GetImage(); img != nil {
		imageRef = strings.TrimSpace(img.GetName())
		imageDigest = strings.TrimSpace(img.GetDigest())
	}

	if imageRef == "" || imageDigest == "" {
		ctrAnns := ctr.GetAnnotations()
		for _, key := range []string{
			"io.kubernetes.cri.image-name",
			"io.kubernetes.cri-o.ImageName",
			"io.kubernetes.cri-o.ImageRef",
		} {
			criImg := ctrAnns[key]
			if criImg == "" {
				continue
			}
			parsedRef, parsedDigest := ExtractImageDigest(criImg)
			if key == "io.kubernetes.cri-o.ImageRef" && parsedDigest == "" &&
				(strings.HasPrefix(parsedRef, "sha256:") || strings.HasPrefix(parsedRef, "sha512:")) {
				// A bare digest; validated (and rejected if malformed) below.
				if imageDigest == "" {
					imageDigest = parsedRef
				}
			} else {
				if imageRef == "" {
					imageRef = parsedRef
				}
				if imageDigest == "" {
					imageDigest = parsedDigest
				}
			}
			if imageRef != "" && imageDigest != "" {
				break
			}
		}
	}

	// Fall back to explicit Pod annotations only when CRI metadata is absent
	// (e.g. older containerd versions that do not populate Container.Image).
	if imageRef == "" {
		imageRef = cfg.BaseImage
	}
	if imageDigest == "" {
		imageDigest = cfg.BaseDigest
	}

	// Normalize when imageRef itself carries @sha256:...
	if imageDigest == "" && imageRef != "" {
		parsedRef, parsedDigest := ExtractImageDigest(imageRef)
		if parsedDigest != "" {
			imageRef = parsedRef
			imageDigest = parsedDigest
		}
	}
	if err := validateImageRef(imageRef); err != nil {
		return "", "", fmt.Errorf("image reference %q: %w", imageRef, err)
	}
	if err := validateDigest(imageDigest); err != nil {
		return "", "", fmt.Errorf("image digest %q: %w", imageDigest, err)
	}
	return imageRef, imageDigest, nil
}

func computeShmBytes(percent int, ctr *api.Container) int64 {
	if percent < 1 || percent > 100 {
		return 0
	}
	mem := ctr.GetLinux().GetResources().GetMemory()
	if mem == nil || mem.GetLimit() == nil {
		return 0
	}
	limit := mem.GetLimit().GetValue()
	if limit <= 0 {
		return 0
	}
	// Overflow-safe computation for large memory limits (e.g. math.MaxInt64).
	pct := int64(percent)
	bytes := (limit/100)*pct + ((limit%100)*pct)/100
	return (bytes / shmPageSize) * shmPageSize
}
