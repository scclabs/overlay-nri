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
	"path"
	"strconv"
	"strings"

	"github.com/containerd/nri/pkg/api"
)

// DefaultHookPath is where the DaemonSet installs the static binary on the host
// so runc can invoke it as an OCI CreateContainer hook.
const DefaultHookPath = "/opt/overlay-nri/bin/overlay-nri"

// Plugin implements the stateless containerd NRI CreateContainer plugin.
// It performs zero disk I/O inside CreateContainer so it always completes well
// below containerd's 2s plugin_request_timeout; actual disk metadata validation,
// reset, xattr migration and OverlayFS assembly run inside the injected OCI
// CreateContainer hook.
type Plugin struct {
	HookPath string
	Logf     func(format string, args ...any)
}

func (p *Plugin) logf(format string, args ...any) {
	if p.Logf != nil {
		p.Logf(format, args...)
	}
}

func (p *Plugin) hookPath() string {
	if p.HookPath != "" {
		return p.HookPath
	}
	return DefaultHookPath
}

// Configure subscribes exclusively to CreateContainer events.
func (p *Plugin) Configure(_ context.Context, _, runtimeName, runtimeVersion string) (api.EventMask, error) {
	p.logf("Configured NRI plugin for runtime=%s version=%s", runtimeName, runtimeVersion)
	return api.ParseEventMask("CreateContainer")
}

// CreateContainer intercepts containers opted in via overlay.nri.scclabs.dev/mount.<c>,
// removes the raw rootdisk mount from the container's visible mount table, and
// injects the OCI CreateContainer hook that assembles the userxattr OverlayFS.
func (p *Plugin) CreateContainer(
	_ context.Context, pod *api.PodSandbox, ctr *api.Container,
) (*api.ContainerAdjustment, []*api.ContainerUpdate, error) {
	if pod == nil || ctr == nil {
		return nil, nil, nil
	}
	cfg, err := ParseContainerConfig(pod.GetAnnotations(), ctr.GetName())
	if err != nil {
		return nil, nil, err
	}
	if cfg == nil {
		return nil, nil, nil
	}

	var rootMount *api.Mount
	for _, m := range ctr.GetMounts() {
		if path.Clean(m.GetDestination()) == cfg.MountPath {
			rootMount = m
			break
		}
	}
	if rootMount == nil || strings.TrimSpace(rootMount.GetSource()) == "" {
		return nil, nil, fmt.Errorf(
			"overlay-nri: pod %s/%s container %q requests mount %q, but no matching volume mount was found",
			pod.GetNamespace(), pod.GetName(), ctr.GetName(), cfg.MountPath)
	}

	imageRef, imageDigest := resolveContainerImage(cfg, ctr)
	hookArgs := []string{
		p.hookPath(),
		"--oci-hook",
		"--rootdisk=" + rootMount.GetSource(),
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
	if shmBytes := computeShmBytes(cfg.ShmSizePercent, ctr); shmBytes > 0 {
		hookArgs = append(hookArgs, "--shm-bytes="+strconv.FormatInt(shmBytes, 10))
	}

	adjust := &api.ContainerAdjustment{}
	adjust.RemoveMount(rootMount.GetDestination())
	adjust.AddHooks(&api.Hooks{
		CreateContainer: []*api.Hook{
			{
				Path: p.hookPath(),
				Args: hookArgs,
			},
		},
	})

	p.logf("Injected overlay hook pod=%s/%s container=%s rootdisk=%s reset=%t",
		pod.GetNamespace(), pod.GetName(), ctr.GetName(), rootMount.GetSource(), cfg.Reset)
	return adjust, nil, nil
}

// resolveContainerImage picks the base image reference and immutable digest,
// preferring explicit annotations (required on containerd < 2.1 where NRI
// Container.Image is not populated) and falling back to NRI Container.Image and
// CRI image-name annotations.
func resolveContainerImage(cfg *ContainerConfig, ctr *api.Container) (imageRef, imageDigest string) {
	imageRef = cfg.BaseImage
	imageDigest = cfg.BaseDigest

	if img := ctr.GetImage(); img != nil {
		if imageRef == "" {
			imageRef = strings.TrimSpace(img.GetName())
		}
		if imageDigest == "" {
			imageDigest = strings.TrimSpace(img.GetDigest())
		}
	}

	if imageRef == "" || imageDigest == "" {
		if criImg := ctr.GetAnnotations()["io.kubernetes.cri.image-name"]; criImg != "" {
			parsedRef, parsedDigest := ExtractImageDigest(criImg)
			if imageRef == "" {
				imageRef = parsedRef
			}
			if imageDigest == "" {
				imageDigest = parsedDigest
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
	return imageRef, imageDigest
}

const shmPageSize = 4096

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
	return limit * int64(percent) / 100 / shmPageSize * shmPageSize
}
