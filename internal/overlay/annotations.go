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
	"math"
	"path"
	"strconv"
	"strings"
	"unicode"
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

	// AnnotationResetGenerationPrefix resets upper/ and work/ once whenever the
	// generation string differs from the recorded base-image.json resetGeneration:
	//   overlay.nri.scclabs.dev/reset-generation.<c>: "v2"
	AnnotationResetGenerationPrefix = AnnotationPrefix + "reset-generation."

	// AnnotationOnDigestMismatchPrefix controls behavior when upper/ is non-empty
	// and the container's base image digest differs from the pinned digest:
	//   overlay.nri.scclabs.dev/on-digest-mismatch.<c>: "fail" | "reset" | "allow"
	AnnotationOnDigestMismatchPrefix = AnnotationPrefix + "on-digest-mismatch."

	// AnnotationShmSizePercentPrefix optionally resizes /dev/shm tmpfs to a
	// percentage (1-100) of the container's cgroup memory limit:
	//   overlay.nri.scclabs.dev/shm-size-percent.<c>: "50"
	AnnotationShmSizePercentPrefix = AnnotationPrefix + "shm-size-percent."

	// AnnotationShmSizePrefix optionally resizes /dev/shm tmpfs to an explicit
	// byte quantity (mutually exclusive with shm-size-percent.<c>):
	//   overlay.nri.scclabs.dev/shm-size.<c>: "2Gi"
	AnnotationShmSizePrefix = AnnotationPrefix + "shm-size."

	// AnnotationEphemeralPathsPrefix specifies a comma-separated list of container
	// paths to mount as container-local tmpfs inside the merged root:
	//   overlay.nri.scclabs.dev/ephemeral-paths.<c>: "/tmp,/var/cache"
	AnnotationEphemeralPathsPrefix = AnnotationPrefix + "ephemeral-paths."

	// AnnotationLowerMountsPrefix specifies a comma-separated list of existing
	// container volume mounts to remove and stack as read-only OverlayFS lowerdirs:
	//   overlay.nri.scclabs.dev/lower-mounts.<c>: "/opt/sdk,/opt/models"
	AnnotationLowerMountsPrefix = AnnotationPrefix + "lower-mounts."

	// AnnotationSubDirPrefix isolates a container's upper/work/.meta inside a
	// relative subdirectory of the rootdisk volume:
	//   overlay.nri.scclabs.dev/subdir.<c>: "team-a/devbox"
	AnnotationSubDirPrefix = AnnotationPrefix + "subdir."

	// AnnotationVolatilePrefix enables OverlayFS "volatile" mount option when "true":
	//   overlay.nri.scclabs.dev/volatile.<c>: "true"
	AnnotationVolatilePrefix = AnnotationPrefix + "volatile."

	// AnnotationBaseImagePrefix optionally records the human-readable base
	// image reference (used on containerd < 2.1 where NRI container.Image is absent).
	AnnotationBaseImagePrefix = AnnotationPrefix + "base-image."

	// AnnotationBaseDigestPrefix optionally pins the immutable base image digest
	// (takes precedence over NRI container.Image.Digest for containerd 1.7/2.0 compatibility).
	AnnotationBaseDigestPrefix = AnnotationPrefix + "base-digest."

	digestMismatchFail  = "fail"
	digestMismatchReset = "reset"
	digestMismatchAllow = "allow"

	shmPageSize           = 4096
	maxPathLen            = 4096
	maxAnnotationValueLen = 512
	maxResetGenerationLen = 128
	maxSubDirLen          = 256
	maxEphemeralPaths     = 32
	maxLowerMounts        = 16
)

// ContainerConfig is the parsed overlay configuration for one container.
type ContainerConfig struct {
	MountPath        string
	Reset            bool
	ResetGeneration  string
	OnDigestMismatch string
	ShmSizePercent   int
	ShmSizeBytes     int64
	EphemeralPaths   []string
	LowerMounts      []string
	SubDir           string
	Volatile         bool
	BaseImage        string
	BaseDigest       string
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
		MountPath:        cleanMount,
		OnDigestMismatch: digestMismatchFail,
		BaseImage:        baseImage,
		BaseDigest:       baseDigest,
	}

	if rawReset, ok := lookupPrefixedAnnotation(annotations, AnnotationResetPrefix, containerName); ok {
		if hasControlChars(rawReset) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationResetPrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawReset); trimmed != "" {
			v, err := strconv.ParseBool(trimmed)
			if err != nil {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationResetPrefix, containerName, trimmed, err)
			}
			cfg.Reset = v
		}
	}

	if rawGen, ok := lookupPrefixedAnnotation(annotations, AnnotationResetGenerationPrefix, containerName); ok {
		if hasControlChars(rawGen) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationResetGenerationPrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawGen); trimmed != "" {
			if err := validateResetGeneration(trimmed); err != nil {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: %w", AnnotationResetGenerationPrefix, containerName, err)
			}
			cfg.ResetGeneration = trimmed
		}
	}

	if rawMismatch, ok := lookupPrefixedAnnotation(annotations, AnnotationOnDigestMismatchPrefix, containerName); ok {
		if hasControlChars(rawMismatch) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationOnDigestMismatchPrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawMismatch); trimmed != "" {
			switch trimmed {
			case digestMismatchFail, digestMismatchReset, digestMismatchAllow:
				cfg.OnDigestMismatch = trimmed
			default:
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: must be %q, %q, or %q",
					AnnotationOnDigestMismatchPrefix, containerName, trimmed, digestMismatchFail, digestMismatchReset, digestMismatchAllow)
			}
		}
	}

	var hasShmPct bool
	if rawShm, ok := lookupPrefixedAnnotation(annotations, AnnotationShmSizePercentPrefix, containerName); ok {
		if hasControlChars(rawShm) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationShmSizePercentPrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawShm); trimmed != "" {
			hasShmPct = true
			pct, err := strconv.Atoi(trimmed)
			if err != nil || pct < 1 || pct > 100 {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: must be an integer between 1 and 100",
					AnnotationShmSizePercentPrefix, containerName, trimmed)
			}
			cfg.ShmSizePercent = pct
		}
	}

	if rawShmSize, ok := lookupPrefixedAnnotation(annotations, AnnotationShmSizePrefix, containerName); ok {
		if hasControlChars(rawShmSize) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationShmSizePrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawShmSize); trimmed != "" {
			if hasShmPct {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: mutually exclusive with %s%s",
					AnnotationShmSizePrefix, containerName, AnnotationShmSizePercentPrefix, containerName)
			}
			sz, err := ParseByteSize(trimmed)
			if err != nil {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationShmSizePrefix, containerName, rawShmSize, err)
			}
			cfg.ShmSizeBytes = sz
		}
	}

	if rawEph, ok := lookupPrefixedAnnotation(annotations, AnnotationEphemeralPathsPrefix, containerName); ok {
		paths, err := parseCSVContainerPaths(rawEph, cleanMount, maxEphemeralPaths)
		if err != nil {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: %w", AnnotationEphemeralPathsPrefix, containerName, err)
		}
		cfg.EphemeralPaths = paths
	}

	if rawLower, ok := lookupPrefixedAnnotation(annotations, AnnotationLowerMountsPrefix, containerName); ok {
		mounts, err := parseCSVContainerPaths(rawLower, cleanMount, maxLowerMounts)
		if err != nil {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: %w", AnnotationLowerMountsPrefix, containerName, err)
		}
		cfg.LowerMounts = mounts
	}

	if rawSubDir, ok := lookupPrefixedAnnotation(annotations, AnnotationSubDirPrefix, containerName); ok {
		if err := ValidateSubDir(rawSubDir); err != nil {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationSubDirPrefix, containerName, rawSubDir, err)
		}
		cfg.SubDir = strings.TrimSpace(rawSubDir)
	}

	if rawVolatile, ok := lookupPrefixedAnnotation(annotations, AnnotationVolatilePrefix, containerName); ok {
		if hasControlChars(rawVolatile) {
			return ContainerConfig{}, false, fmt.Errorf("invalid %s%s: must not contain control characters", AnnotationVolatilePrefix, containerName)
		}
		if trimmed := strings.TrimSpace(rawVolatile); trimmed != "" {
			v, err := strconv.ParseBool(trimmed)
			if err != nil {
				return ContainerConfig{}, false, fmt.Errorf("invalid %s%s %q: %w", AnnotationVolatilePrefix, containerName, trimmed, err)
			}
			cfg.Volatile = v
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

// ParseByteSize parses a Kubernetes-style byte quantity (plain integer bytes or
// Ki/Mi/Gi/Ti/Pi binary and K/k/M/G/T/P decimal suffixes). It rejects control
// characters, empty strings, non-positive values, unknown suffixes, int64
// overflows, and sizes smaller than 4096 bytes, rounding down to a 4096-byte
// page boundary.
func ParseByteSize(s string) (int64, error) {
	if hasControlChars(s) {
		return 0, fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return 0, fmt.Errorf("byte size must not be empty")
	}
	if trimmed[0] == '-' {
		return 0, fmt.Errorf("byte size %q must be positive", trimmed)
	}
	i := 0
	for i < len(trimmed) && trimmed[i] >= '0' && trimmed[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, fmt.Errorf("invalid byte size %q: missing numeric prefix", trimmed)
	}
	numStr := trimmed[:i]
	suffix := trimmed[i:]

	var mult int64
	switch suffix {
	case "":
		mult = 1
	case "Ki":
		mult = 1 << 10
	case "Mi":
		mult = 1 << 20
	case "Gi":
		mult = 1 << 30
	case "Ti":
		mult = 1 << 40
	case "Pi":
		mult = 1 << 50
	case "K", "k":
		mult = 1000
	case "M":
		mult = 1000 * 1000
	case "G":
		mult = 1000 * 1000 * 1000
	case "T":
		mult = 1000 * 1000 * 1000 * 1000
	case "P":
		mult = 1000 * 1000 * 1000 * 1000 * 1000
	default:
		return 0, fmt.Errorf("invalid byte size %q: unknown suffix %q", trimmed, suffix)
	}

	val, err := strconv.ParseInt(numStr, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid byte size %q: %w", trimmed, err)
	}
	if val <= 0 {
		return 0, fmt.Errorf("byte size %q must be greater than zero", trimmed)
	}
	if val > math.MaxInt64/mult {
		return 0, fmt.Errorf("byte size %q overflows int64", trimmed)
	}
	bytes := val * mult
	if bytes < shmPageSize {
		return 0, fmt.Errorf("byte size %q (%d bytes) must be at least %d bytes", trimmed, bytes, shmPageSize)
	}
	return (bytes / shmPageSize) * shmPageSize, nil
}

func validateResetGeneration(gen string) error {
	if len(gen) > maxResetGenerationLen {
		return fmt.Errorf("exceeds maximum length %d", maxResetGenerationLen)
	}
	if hasControlChars(gen) || strings.ContainsFunc(gen, unicode.IsSpace) {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	return nil
}

func parseCSVContainerPaths(raw, mountPath string, maxCount int) ([]string, error) {
	if hasControlChars(raw) {
		return nil, fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	var out []string
	var seen map[string]struct{}
	entryCount := 0
	for rest := trimmed; ; {
		idx := strings.IndexByte(rest, ',')
		var part string
		if idx < 0 {
			part = rest
		} else {
			part = rest[:idx]
		}
		entryCount++
		if entryCount > maxCount*4 {
			return nil, fmt.Errorf("exceeds maximum of %d paths", maxCount)
		}
		p := strings.TrimSpace(part)
		if p == "" {
			return nil, fmt.Errorf("CSV must not contain empty entries")
		}
		if err := validateContainerPath(p); err != nil {
			return nil, fmt.Errorf("invalid path %q: %w", p, err)
		}
		clean := cleanAbsPath(p)
		if isReservedContainerMount(clean) {
			return nil, fmt.Errorf("invalid path %q: reserved system path", p)
		}
		if clean == mountPath {
			return nil, fmt.Errorf("invalid path %q: must not equal rootdisk mount path %q", p, mountPath)
		}
		if seen == nil {
			seen = make(map[string]struct{}, 4)
		}
		if _, dup := seen[clean]; !dup {
			if len(out) >= maxCount {
				return nil, fmt.Errorf("exceeds maximum of %d unique paths", maxCount)
			}
			seen[clean] = struct{}{}
			out = append(out, clean)
		}
		if idx < 0 {
			break
		}
		rest = rest[idx+1:]
	}
	return out, nil
}

// ValidateSubDir validates a relative subdirectory path used to isolate a
// container's upper/work/.meta directories within a shared rootdisk volume.
func ValidateSubDir(p string) error {
	if hasControlChars(p) {
		return fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return fmt.Errorf("subdir must not be empty")
	}
	if len(trimmed) > maxSubDirLen {
		return fmt.Errorf("subdir exceeds maximum length %d", maxSubDirLen)
	}
	if trimmed[0] == '/' {
		return fmt.Errorf("subdir must be a relative path")
	}
	if strings.HasSuffix(trimmed, "/") {
		return fmt.Errorf("subdir must not end with '/'")
	}
	if strings.Contains(trimmed, "//") || strings.ContainsAny(trimmed, ",\\:") {
		return fmt.Errorf("subdir must be clean and contain no '//', ',', '\\', or ':'")
	}
	for seg := range strings.SplitSeq(trimmed, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("subdir must not contain '.' or '..' segments")
		}
	}
	clean := path.Clean(trimmed)
	if clean == "." || clean == ".." || clean != trimmed {
		return fmt.Errorf("subdir must be a clean relative path")
	}
	return nil
}

// ValidateAllowedPrefix validates a configured host path prefix for rootdisk
// policy allowlists.
func ValidateAllowedPrefix(p string) error {
	if hasControlChars(p) {
		return fmt.Errorf("must not contain control characters")
	}
	trimmed := strings.TrimSpace(p)
	if trimmed == "" {
		return fmt.Errorf("allowed prefix must not be empty")
	}
	return validateHostPath(trimmed)
}

// MatchPathPrefix reports whether target equals prefix or lies beneath prefix
// at a directory boundary (or prefix is "/").
func MatchPathPrefix(target, prefix string) bool {
	target = strings.TrimSpace(target)
	prefix = strings.TrimSpace(prefix)
	if target == "" || prefix == "" || target[0] != '/' || prefix[0] != '/' {
		return false
	}
	cleanTarget := path.Clean(target)
	cleanPrefix := path.Clean(prefix)
	if cleanPrefix == "/" {
		return true
	}
	return cleanTarget == cleanPrefix || strings.HasPrefix(cleanTarget, cleanPrefix+"/")
}
