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
	"path"
	"strconv"
	"strings"
)

const (
	// AnnotationPrefix namespaces all Pod annotations consumed by overlay-nri.
	AnnotationPrefix = "overlay.nri.scclabs.dev/"

	// AnnotationMountPrefix enables persistent rootfs overlay for container <c>:
	//   overlay.nri.scclabs.dev/mount.<c>: "/mnt/.devbox-rootdisk"
	AnnotationMountPrefix = AnnotationPrefix + "mount."

	// AnnotationResetPrefix atomically clears upper/ and work/ before mounting
	// when set to "true":
	//   overlay.nri.scclabs.dev/reset.<c>: "true"
	AnnotationResetPrefix = AnnotationPrefix + "reset."

	// AnnotationShmSizePercentPrefix optionally resizes /dev/shm tmpfs to a
	// percentage (1-100) of the container's cgroup memory limit:
	//   overlay.nri.scclabs.dev/shm-size-percent.<c>: "50"
	AnnotationShmSizePercentPrefix = AnnotationPrefix + "shm-size-percent."

	// AnnotationBaseImagePrefix optionally records the human-readable base
	// image reference (used on containerd < 2.1 where NRI container.Image is absent).
	AnnotationBaseImagePrefix = AnnotationPrefix + "base-image."

	// AnnotationBaseDigestPrefix optionally pins the immutable base image digest
	// (takes precedence over NRI container.Image.Digest for containerd 1.7/2.0 compatibility).
	AnnotationBaseDigestPrefix = AnnotationPrefix + "base-digest."
)

// ContainerConfig is the parsed overlay configuration for one container.
type ContainerConfig struct {
	MountPath      string
	Reset          bool
	ShmSizePercent int
	BaseImage      string
	BaseDigest     string
}

// ParseContainerConfig extracts the overlay-nri configuration for containerName
// from Pod annotations. It returns (nil, nil) when overlay-nri is not enabled
// for that container.
func ParseContainerConfig(annotations map[string]string, containerName string) (*ContainerConfig, error) {
	if len(annotations) == 0 || containerName == "" {
		return nil, nil
	}
	rawMount, ok := annotations[AnnotationMountPrefix+containerName]
	if !ok {
		return nil, nil
	}
	mountPath := strings.TrimSpace(rawMount)
	if err := validateContainerPath(mountPath); err != nil {
		return nil, fmt.Errorf("invalid %s%s %q: %w", AnnotationMountPrefix, containerName, rawMount, err)
	}

	cfg := &ContainerConfig{
		MountPath:  path.Clean(mountPath),
		BaseImage:  strings.TrimSpace(annotations[AnnotationBaseImagePrefix+containerName]),
		BaseDigest: strings.TrimSpace(annotations[AnnotationBaseDigestPrefix+containerName]),
	}

	if rawReset := strings.TrimSpace(annotations[AnnotationResetPrefix+containerName]); rawReset != "" {
		v, err := strconv.ParseBool(rawReset)
		if err != nil {
			return nil, fmt.Errorf("invalid %s%s %q: %w", AnnotationResetPrefix, containerName, rawReset, err)
		}
		cfg.Reset = v
	}

	if rawShm := strings.TrimSpace(annotations[AnnotationShmSizePercentPrefix+containerName]); rawShm != "" {
		pct, err := strconv.Atoi(rawShm)
		if err != nil || pct < 1 || pct > 100 {
			return nil, fmt.Errorf("invalid %s%s %q: must be an integer between 1 and 100",
				AnnotationShmSizePercentPrefix, containerName, rawShm)
		}
		cfg.ShmSizePercent = pct
	}

	return cfg, nil
}

func validateContainerPath(p string) error {
	if p == "" || !strings.HasPrefix(p, "/") || p == "/" {
		return fmt.Errorf("must be a non-root absolute path")
	}
	if strings.Contains(p, "//") || strings.ContainsAny(p, ",\\") {
		return fmt.Errorf("must be clean and contain no '//', ',' or '\\'")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == ".." {
			return fmt.Errorf("must not contain '..'")
		}
	}
	return nil
}

// ExtractImageDigest splits a "repo@sha256:..." reference into image and digest.
func ExtractImageDigest(ref string) (imageRef, digest string) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", ""
	}
	if idx := strings.LastIndex(ref, "@"); idx > 0 {
		d := ref[idx+1:]
		if strings.Contains(d, ":") {
			return ref[:idx], d
		}
	}
	return ref, ""
}

// normalizeDigest extracts the canonical "<algo>:<hex>" digest from either a
// bare digest or a "repo@<algo>:<hex>" reference.
func normalizeDigest(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.LastIndex(s, "@"); idx >= 0 && idx+1 < len(s) {
		return s[idx+1:]
	}
	return s
}
