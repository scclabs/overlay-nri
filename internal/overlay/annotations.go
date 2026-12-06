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

	maxPathLen            = 4096
	maxAnnotationValueLen = 512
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
	cfg, ok, err := parseContainerConfig(annotations, containerName)
	if err != nil || !ok {
		return nil, err
	}
	out := new(ContainerConfig)
	*out = cfg
	return out, nil
}

// parseContainerConfig is the zero-heap-allocation fast path used by CreateContainer
// when a Pod does not opt in (or avoids extra ContainerConfig heap allocation).
func parseContainerConfig(annotations map[string]string, containerName string) (ContainerConfig, bool, error) {
	if len(annotations) == 0 || containerName == "" {
		return ContainerConfig{}, false, nil
	}
	rawMount, ok := lookupPrefixedAnnotation(annotations, AnnotationMountPrefix, containerName)
	if !ok {
		return ContainerConfig{}, false, nil
	}
	if hasControlChars(rawMount) {
		return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: must not contain control characters", AnnotationMountPrefix, containerName, rawMount)
	}
	mountPath := strings.TrimSpace(rawMount)
	if err := validateContainerPath(mountPath); err != nil {
		return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationMountPrefix, containerName, rawMount, err)
	}
	cleanMount := cleanAbsPath(mountPath)
	if isReservedContainerMount(cleanMount) {
		return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: reserved system path", AnnotationMountPrefix, containerName, rawMount)
	}

	var baseImage string
	if rawImg, ok := lookupPrefixedAnnotation(annotations, AnnotationBaseImagePrefix, containerName); ok {
		if hasControlChars(rawImg) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationBaseImagePrefix, containerName)
		}
		baseImage = strings.TrimSpace(rawImg)
		if err := validateImageRef(baseImage); err != nil {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: %w", AnnotationBaseImagePrefix, containerName, err)
		}
	}

	var baseDigest string
	if rawDigest, ok := lookupPrefixedAnnotation(annotations, AnnotationBaseDigestPrefix, containerName); ok {
		if hasControlChars(rawDigest) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationBaseDigestPrefix, containerName)
		}
		baseDigest = strings.TrimSpace(rawDigest)
		if err := validateDigest(baseDigest); err != nil {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: %w", AnnotationBaseDigestPrefix, containerName, err)
		}
	}

	cfg := ContainerConfig{
		MountPath:  cleanMount,
		BaseImage:  baseImage,
		BaseDigest: baseDigest,
	}

	if rawReset, ok := lookupPrefixedAnnotation(annotations, AnnotationResetPrefix, containerName); ok {
		if trimmed := strings.TrimSpace(rawReset); trimmed != "" {
			v, err := strconv.ParseBool(trimmed)
			if err != nil {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationResetPrefix, containerName, trimmed, err)
			}
			cfg.Reset = v
		}
	}

	if rawShm, ok := lookupPrefixedAnnotation(annotations, AnnotationShmSizePercentPrefix, containerName); ok {
		if trimmed := strings.TrimSpace(rawShm); trimmed != "" {
			pct, err := strconv.Atoi(trimmed)
			if err != nil || pct < 1 || pct > 100 {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: must be an integer between 1 and 100",
					AnnotationShmSizePercentPrefix, containerName, trimmed)
			}
			cfg.ShmSizePercent = pct
		}
	}

	return cfg, true, nil
}

// lookupPrefixedAnnotation constructs prefix+containerName on the stack when it
// fits in 128 bytes so non-opted-in Pods incur zero heap allocations.
func lookupPrefixedAnnotation(annotations map[string]string, prefix, containerName string) (string, bool) {
	if len(prefix)+len(containerName) <= 128 {
		var buf [128]byte
		n := copy(buf[:], prefix)
		n += copy(buf[n:], containerName)
		v, ok := annotations[string(buf[:n])]
		return v, ok
	}
	v, ok := annotations[prefix+containerName]
	return v, ok
}

func cleanAbsPath(p string) string {
	if len(p) > 1 && p[len(p)-1] != '/' && !strings.Contains(p, "/.") {
		return p
	}
	return path.Clean(p)
}

func hasControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		b := s[i]
		if b < 0x20 || b == 0x7f {
			return true
		}
	}
	return false
}

func validateCleanAbsPath(p string, rejectColon bool) error {
	if p == "" || p[0] != '/' || p == "/" {
		return fmt.Errorf("must be a non-root absolute path")
	}
	if len(p) > maxPathLen {
		return fmt.Errorf("path exceeds maximum length %d", maxPathLen)
	}
	if hasControlChars(p) {
		return fmt.Errorf("must not contain control characters")
	}
	if strings.Contains(p, "//") || strings.ContainsAny(p, ",\\") {
		return fmt.Errorf("must be clean and contain no '//', ',' or '\\'")
	}
	if rejectColon && strings.ContainsRune(p, ':') {
		return fmt.Errorf("must not contain ':'")
	}
	// Check segments without allocation.
	i := 1
	for i <= len(p) {
		end := strings.IndexByte(p[i:], '/')
		var seg string
		if end < 0 {
			seg = p[i:]
			i = len(p) + 1
		} else {
			seg = p[i : i+end]
			i += end + 1
		}
		if seg == ".." || seg == "." {
			return fmt.Errorf("must not contain '.' or '..' segments")
		}
	}
	return nil
}

func validateContainerPath(p string) error {
	return validateCleanAbsPath(p, true)
}

func validateHostPath(p string) error {
	// Host paths (e.g. containerd bundle paths) may legitimately contain ':',
	// which escapeOverlayOpt escapes before passing to overlayfs mount options;
	// commas, backslashes, '..', '//', and control characters remain rejected.
	return validateCleanAbsPath(p, false)
}

func isReservedContainerMount(p string) bool {
	switch p {
	case "/proc", "/sys", "/dev", "/etc/hosts", "/etc/resolv.conf", "/etc/hostname":
		return true
	}
	return strings.HasPrefix(p, "/proc/") ||
		strings.HasPrefix(p, "/sys/") ||
		strings.HasPrefix(p, "/dev/")
}

func validateRootDiskHostPath(p string) error {
	if err := validateHostPath(p); err != nil {
		return err
	}
	clean := cleanAbsPath(p)
	switch clean {
	case "/", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib64",
		"/proc", "/root", "/run", "/sbin", "/sys", "/usr",
		"/var", "/var/run", "/var/lib", "/var/lib/kubelet":
		return fmt.Errorf("refusing reserved host system path %q as rootdisk", clean)
	}
	if strings.HasPrefix(clean, "/proc/") ||
		strings.HasPrefix(clean, "/sys/") ||
		strings.HasPrefix(clean, "/dev/") {
		return fmt.Errorf("refusing virtual filesystem path %q as rootdisk", clean)
	}
	return nil
}

func validateImageRef(ref string) error {
	if ref == "" {
		return nil
	}
	if len(ref) > maxAnnotationValueLen {
		return fmt.Errorf("exceeds maximum length %d", maxAnnotationValueLen)
	}
	if hasControlChars(ref) || strings.ContainsAny(ref, " \t") {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	return nil
}

func validateDigest(d string) error {
	if d == "" {
		return nil
	}
	if len(d) > maxAnnotationValueLen {
		return fmt.Errorf("exceeds maximum length %d", maxAnnotationValueLen)
	}
	if hasControlChars(d) || strings.ContainsAny(d, " \t/\\,") {
		return fmt.Errorf("contains invalid characters")
	}
	colon := strings.IndexByte(d, ':')
	if colon <= 0 || colon == len(d)-1 {
		return fmt.Errorf("must be in '<algo>:<hex>' format")
	}
	algo := d[:colon]
	for i := 0; i < len(algo); i++ {
		if !isDigestAlgoByte(algo[i]) {
			return fmt.Errorf("invalid digest algorithm %q", algo)
		}
	}
	encoded := d[colon+1:]
	for i := 0; i < len(encoded); i++ {
		if !isDigestEncodedByte(encoded[i]) {
			return fmt.Errorf("invalid digest encoding")
		}
	}
	return nil
}

func isDigestAlgoByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '+' || c == '-'
}

func isDigestEncodedByte(c byte) bool {
	return (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F') || (c >= '0' && c <= '9') || c == '=' || c == '_' || c == '-'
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
