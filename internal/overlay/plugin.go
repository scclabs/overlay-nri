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
	"time"

	"github.com/containerd/nri/pkg/api"
)

// DefaultHookPath is where the DaemonSet installs the static binary on the host
// so runc can invoke it as an OCI CreateContainer hook.
const DefaultHookPath = "/opt/overlay-nri/bin/overlay-nri"

// Policy restricts which Pods and host rootdisk paths may opt in to overlay-nri.
type Policy struct {
	AllowedRootdiskPrefixes []string
	AllowedNamespaces       []string
	ExcludedNamespaces      []string
}

// Plugin implements the stateless containerd NRI CreateContainer plugin.
// It performs zero disk I/O inside CreateContainer so it always completes well
// below containerd's 2s plugin_request_timeout; actual disk metadata validation,
// reset, xattr migration and OverlayFS assembly run inside the injected OCI
// CreateContainer hook.
type Plugin struct {
	HookPath        string
	HookTimeout     time.Duration
	InjectStatusEnv bool
	Policy          Policy
	Metrics         *Metrics
	Logger          *slog.Logger
	Logf            func(format string, args ...any)
}

func (p *Plugin) hookPath() string {
	if p.HookPath != "" {
		return p.HookPath
	}
	return DefaultHookPath
}

func (p *Plugin) observeMetric(result string, start time.Time) {
	if p.Metrics != nil {
		p.Metrics.ObserveCreateContainer(result, time.Since(start))
	}
}

// Configure subscribes exclusively to CreateContainer events.
func (p *Plugin) Configure(_ context.Context, _, runtimeName, runtimeVersion string) (api.EventMask, error) {
	if p.Logger != nil {
		p.Logger.Info("Configured NRI plugin", "runtime", runtimeName, "version", runtimeVersion)
	} else if p.Logf != nil {
		p.Logf("Configured NRI plugin for runtime=%s version=%s", runtimeName, runtimeVersion)
	}
	return api.ParseEventMask("CreateContainer")
}

// CreateContainer intercepts containers opted in via overlay.nri.scclabs.dev/mount.<c>,
// removes the raw rootdisk and lower volume mounts from the container's visible
// mount table, optionally adds ephemeral tmpfs mounts, and injects the OCI
// CreateContainer hook that assembles the userxattr OverlayFS.
func (p *Plugin) CreateContainer(
	_ context.Context, pod *api.PodSandbox, ctr *api.Container,
) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	if pod == nil || ctr == nil {
		return nil, nil, nil
	}
	var start time.Time
	if p.Metrics != nil {
		start = time.Now()
	}

	cfg, ok, err := parseContainerConfig(pod.GetAnnotations(), ctr.GetName())
	if err != nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, err
	}
	if !ok {
		p.observeMetric(MetricResultPassthrough, start)
		return nil, nil, nil
	}

	if err := p.checkNamespacePolicy(pod, ctr.GetName()); err != nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, err
	}

	hookBin := p.hookPath()
	if err := validateHostPath(hookBin); err != nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf("overlay-nri: invalid hook path %q: %w", hookBin, err)
	}

	mounts := ctr.GetMounts()
	rootMount := findMount(mounts, cfg.MountPath)
	if rootMount == nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q requests mount %q, but no matching volume mount was found",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), cfg.MountPath)
	}
	rootSrc := strings.TrimSpace(rootMount.GetSource())
	if err := validateRootDiskHostPath(rootSrc); err != nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q invalid rootdisk source %q: %w",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), rootMount.GetSource(), err)
	}
	if slices.Contains(rootMount.GetOptions(), "ro") {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q mount %q is read-only; rootdisk must be writable",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), cfg.MountPath)
	}
	if !p.isAllowedRootdiskSource(rootSrc) {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q rootdisk source %q is not under allowed rootdisk prefixes",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), rootSrc)
	}

	var lowerMountDests []string
	var lowerDirs []string
	if len(cfg.LowerMounts) > 0 {
		lowerMountDests = make([]string, 0, len(cfg.LowerMounts))
		lowerDirs = make([]string, 0, len(cfg.LowerMounts))
		for _, lmDst := range cfg.LowerMounts {
			lm := findMount(mounts, lmDst)
			if lm == nil {
				p.observeMetric(MetricResultRejected, start)
				return nil, nil, fmt.Errorf(
					"overlay-nri: pod %s/%s container %q requests lower-mount %q, but no matching volume mount was found",
					pod.GetNamespace(), pod.GetName(), ctr.GetName(), lmDst)
			}
			lowerSrc := strings.TrimSpace(lm.GetSource())
			if err := validateRootDiskHostPath(lowerSrc); err != nil {
				p.observeMetric(MetricResultRejected, start)
				return nil, nil, fmt.Errorf(
					"overlay-nri: pod %s/%s container %q invalid lower-mount source %q: %w",
					pod.GetNamespace(), pod.GetName(), ctr.GetName(), lm.GetSource(), err)
			}
			if !p.isAllowedRootdiskSource(lowerSrc) {
				p.observeMetric(MetricResultRejected, start)
				return nil, nil, fmt.Errorf(
					"overlay-nri: pod %s/%s container %q lower-mount source %q is not under allowed rootdisk prefixes",
					pod.GetNamespace(), pod.GetName(), ctr.GetName(), lowerSrc)
			}
			lowerMountDests = append(lowerMountDests, lm.GetDestination())
			lowerDirs = append(lowerDirs, lowerSrc)
		}
	}

	imageRef, imageDigest, err := resolveContainerImage(&cfg, ctr)
	if err != nil {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q invalid image metadata: %w",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), err)
	}
	if hasControlChars(imageRef) || hasControlChars(imageDigest) {
		p.observeMetric(MetricResultRejected, start)
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q image metadata contains control characters",
			pod.GetNamespace(), pod.GetName(), ctr.GetName())
	}

	shmBytes := cfg.ShmSizeBytes
	if shmBytes <= 0 && cfg.ShmSizePercent > 0 {
		shmBytes = computeShmBytes(cfg.ShmSizePercent, ctr)
		if shmBytes == 0 {
			if p.Logger != nil {
				p.Logger.Warn("Skipping /dev/shm resize due to missing container memory limit",
					"pod", pod.GetNamespace()+"/"+pod.GetName(),
					"container", ctr.GetName(),
					"shmSizePercent", cfg.ShmSizePercent)
			} else if p.Logf != nil {
				p.Logf("WARN: skipping /dev/shm resize due to missing memory limit pod=%s/%s container=%s shmSizePercent=%d",
					pod.GetNamespace(), pod.GetName(), ctr.GetName(), cfg.ShmSizePercent)
			}
		}
	}

	hookArgs := make([]string, 0, 10+len(lowerDirs))
	hookArgs = append(hookArgs, hookBin, "--oci-hook", "--rootdisk="+rootSrc)
	if cfg.SubDir != "" {
		hookArgs = append(hookArgs, "--subdir="+cfg.SubDir)
	}
	for _, dir := range lowerDirs {
		hookArgs = append(hookArgs, "--lower-dir="+dir)
	}
	if imageRef != "" {
		hookArgs = append(hookArgs, "--image="+imageRef)
	}
	if imageDigest != "" {
		hookArgs = append(hookArgs, "--digest="+imageDigest)
	}
	if cfg.Reset {
		hookArgs = append(hookArgs, "--reset")
	}
	if cfg.ResetGeneration != "" {
		hookArgs = append(hookArgs, "--reset-generation="+cfg.ResetGeneration)
	}
	if cfg.OnDigestMismatch != "" && cfg.OnDigestMismatch != digestMismatchFail {
		hookArgs = append(hookArgs, "--on-digest-mismatch="+cfg.OnDigestMismatch)
	}
	if cfg.Volatile {
		hookArgs = append(hookArgs, "--volatile")
	}
	if shmBytes > 0 {
		var buf [32]byte
		b := append(buf[:0], "--shm-bytes="...)
		b = strconv.AppendInt(b, shmBytes, 10)
		hookArgs = append(hookArgs, string(b))
	}

	adjust := &api.ContainerAdjustment{}
	adjust.RemoveMount(rootMount.GetDestination())
	for _, dst := range lowerMountDests {
		adjust.RemoveMount(dst)
	}
	for _, ep := range cfg.EphemeralPaths {
		if findMount(mounts, ep) != nil {
			if p.Logger != nil {
				p.Logger.Info("Skipping ephemeral path already mounted in container",
					"pod", pod.GetNamespace()+"/"+pod.GetName(),
					"container", ctr.GetName(),
					"path", ep)
			} else if p.Logf != nil {
				p.Logf("Skipping ephemeral path already mounted pod=%s/%s container=%s path=%s",
					pod.GetNamespace(), pod.GetName(), ctr.GetName(), ep)
			}
			continue
		}
		adjust.AddMount(&api.Mount{
			Destination: ep,
			Type:        "tmpfs",
			Source:      "tmpfs",
			Options:     []string{"rw", "nosuid", "nodev", "relatime"},
		})
	}

	hook := &api.Hook{
		Path: hookBin,
		Args: hookArgs,
	}
	if p.HookTimeout > 0 {
		secs := int(p.HookTimeout / time.Second)
		if secs < 1 {
			secs = 1
		}
		hook.Timeout = api.Int(secs)
	}
	adjust.AddHooks(&api.Hooks{
		CreateContainer: []*api.Hook{hook},
	})
	if p.InjectStatusEnv {
		adjust.AddEnv("OVERLAY_NRI_ACTIVE", "1")
	}

	p.observeMetric(MetricResultInjected, start)
	if p.Logger != nil {
		p.Logger.Info("Injected overlay hook",
			"pod", pod.GetNamespace()+"/"+pod.GetName(),
			"container", ctr.GetName(),
			"rootdisk", rootSrc,
			"subdir", cfg.SubDir,
			"reset", cfg.Reset,
			"resetGeneration", cfg.ResetGeneration,
			"volatile", cfg.Volatile)
	} else if p.Logf != nil {
		p.Logf("Injected overlay hook pod=%s/%s container=%s rootdisk=%s reset=%t",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), rootSrc, cfg.Reset)
	}
	return adjust, nil, nil
}

func (p *Plugin) checkNamespacePolicy(pod *api.PodSandbox, ctrName string) error {
	ns := pod.GetNamespace()
	if len(p.Policy.ExcludedNamespaces) > 0 && slices.Contains(p.Policy.ExcludedNamespaces, ns) {
		return fmt.Errorf("overlay-nri: pod %s/%s container %q namespace %q is excluded by policy",
			ns, pod.GetName(), ctrName, ns)
	}
	if len(p.Policy.AllowedNamespaces) > 0 && !slices.Contains(p.Policy.AllowedNamespaces, ns) {
		return fmt.Errorf("overlay-nri: pod %s/%s container %q namespace %q is not in allowed namespaces",
			ns, pod.GetName(), ctrName, ns)
	}
	return nil
}

func (p *Plugin) isAllowedRootdiskSource(src string) bool {
	if len(p.Policy.AllowedRootdiskPrefixes) == 0 {
		return true
	}
	for _, prefix := range p.Policy.AllowedRootdiskPrefixes {
		if MatchPathPrefix(src, prefix) {
			return true
		}
	}
	return false
}

func findMount(mounts []*api.Mount, target string) *api.Mount {
	for _, m := range mounts {
		dst := m.GetDestination()
		if dst == "" {
			continue
		}
		if dst == target || path.Clean(dst) == target {
			return m
		}
	}
	return nil
}

// resolveContainerImage picks the base image reference and immutable digest,
// preferring explicit annotations (required on containerd < 2.1 where NRI
// Container.Image is not populated) and falling back to NRI Container.Image and
// CRI/CRI-O image annotations.
func resolveContainerImage(cfg *ContainerConfig, ctr *api.Container) (imageRef, imageDigest string, err error) {
	imageRef = cfg.BaseImage
	imageDigest = cfg.BaseDigest

	if img := ctr.GetImage(); img != nil {
		if hasControlChars(img.GetName()) || hasControlChars(img.GetDigest()) {
			return "", "", fmt.Errorf("NRI image metadata contains control characters")
		}
		if imageRef == "" {
			imageRef = strings.TrimSpace(img.GetName())
		}
		if imageDigest == "" {
			imageDigest = strings.TrimSpace(img.GetDigest())
		}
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
			if hasControlChars(criImg) {
				return "", "", fmt.Errorf("annotation %s contains control characters", key)
			}
			parsedRef, parsedDigest := ExtractImageDigest(criImg)
			if key == "io.kubernetes.cri-o.ImageRef" && parsedDigest == "" &&
				(strings.HasPrefix(parsedRef, "sha256:") || strings.HasPrefix(parsedRef, "sha512:")) &&
				validateDigest(parsedRef) == nil {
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

	// Normalize when imageRef itself carries @sha256:...
	if imageDigest == "" && imageRef != "" {
		parsedRef, parsedDigest := ExtractImageDigest(imageRef)
		if parsedDigest != "" {
			imageRef = parsedRef
			imageDigest = parsedDigest
		}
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
