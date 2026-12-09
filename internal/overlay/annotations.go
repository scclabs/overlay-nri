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
	"slices"
	"strconv"
	"strings"
	"unicode"
)

// Annotation keys are "<prefix><key>.<container>" where <prefix> defaults to
// DefaultAnnotationPrefix and may be overridden with --annotation-prefix.
const (
	// AnnotationKeyMount enables the persistent rootfs overlay for container <c>:
	//   <prefix>mount.<c>: "/mnt/.overlay-rootdisk"
	AnnotationKeyMount = "mount."
	// AnnotationKeyReset atomically clears upper/ and work/ before mounting when "true".
	AnnotationKeyReset = "reset."
	// AnnotationKeyResetGeneration resets upper/ and work/ once whenever the value
	// differs from the resetGeneration recorded in base-image.json.
	AnnotationKeyResetGeneration = "reset-generation."
	// AnnotationKeyOnDigestMismatch selects "fail" | "reset" | "allow" when upper/
	// is non-empty and the base image digest differs from the pinned digest.
	AnnotationKeyOnDigestMismatch = "on-digest-mismatch."
	// AnnotationKeyShmSizePercent resizes /dev/shm to 1-100% of the memory limit.
	AnnotationKeyShmSizePercent = "shm-size-percent."
	// AnnotationKeyShmSize resizes /dev/shm to an explicit byte quantity
	// (mutually exclusive with shm-size-percent).
	AnnotationKeyShmSize = "shm-size."
	// AnnotationKeyEphemeralPaths lists container paths mounted as tmpfs.
	AnnotationKeyEphemeralPaths = "ephemeral-paths."
	// AnnotationKeyLowerMounts lists container volume mounts removed from the
	// container and stacked as read-only OverlayFS lowerdirs above the image.
	AnnotationKeyLowerMounts = "lower-mounts."
	// AnnotationKeySubDir isolates upper/work/.meta inside a relative subdirectory.
	AnnotationKeySubDir = "subdir."
	// AnnotationKeyVolatile enables the OverlayFS "volatile" mount option when "true".
	AnnotationKeyVolatile = "volatile."
	// AnnotationKeyBaseImage records the human-readable base image reference.
	AnnotationKeyBaseImage = "base-image."
	// AnnotationKeyBaseDigest pins the immutable base image digest and takes
	// precedence over runtime-provided image metadata.
	AnnotationKeyBaseDigest = "base-digest."
)

// Full annotation key prefixes under DefaultAnnotationPrefix.
const (
	AnnotationMountPrefix            = DefaultAnnotationPrefix + AnnotationKeyMount
	AnnotationResetPrefix            = DefaultAnnotationPrefix + AnnotationKeyReset
	AnnotationResetGenerationPrefix  = DefaultAnnotationPrefix + AnnotationKeyResetGeneration
	AnnotationOnDigestMismatchPrefix = DefaultAnnotationPrefix + AnnotationKeyOnDigestMismatch
	AnnotationShmSizePercentPrefix   = DefaultAnnotationPrefix + AnnotationKeyShmSizePercent
	AnnotationShmSizePrefix          = DefaultAnnotationPrefix + AnnotationKeyShmSize
	AnnotationEphemeralPathsPrefix   = DefaultAnnotationPrefix + AnnotationKeyEphemeralPaths
	AnnotationLowerMountsPrefix      = DefaultAnnotationPrefix + AnnotationKeyLowerMounts
	AnnotationSubDirPrefix           = DefaultAnnotationPrefix + AnnotationKeySubDir
	AnnotationVolatilePrefix         = DefaultAnnotationPrefix + AnnotationKeyVolatile
	AnnotationBaseImagePrefix        = DefaultAnnotationPrefix + AnnotationKeyBaseImage
	AnnotationBaseDigestPrefix       = DefaultAnnotationPrefix + AnnotationKeyBaseDigest
)

const (
	shmPageSize           = 4096
	maxPathLen            = 4096
	maxAnnotationValueLen = 512
	maxResetGenerationLen = 128
	maxSubDirLen          = 256
	maxEphemeralPaths     = 32
	maxLowerMounts        = 16
	maxAnnotationPrefix   = 200
	annotationKeyBufLen   = 256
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
// from Pod annotations under DefaultAnnotationPrefix. It returns (nil, nil) when
// overlay-nri is not enabled for that container.
func ParseContainerConfig(annotations map[string]string, containerName string) (*ContainerConfig, error) {
	return ParseContainerConfigWithPrefix(annotations, DefaultAnnotationPrefix, containerName)
}

// ParseContainerConfigWithPrefix is ParseContainerConfig with a custom
// annotation prefix (validated by ValidateAnnotationPrefix).
func ParseContainerConfigWithPrefix(annotations map[string]string, prefix, containerName string) (*ContainerConfig, error) {
	if err := ValidateAnnotationPrefix(prefix); err != nil {
		return nil, err
	}
	cfg, ok, err := parseContainerConfig(annotations, prefix, containerName)
	if err != nil || !ok {
		return nil, err
	}
	out := new(ContainerConfig) // allocate only for opted-in containers
	*out = cfg
	return out, nil
}

// annotationReader looks up "<prefix><key><container>" keys without heap
// allocations when the key fits into a stack buffer.
type annotationReader struct {
	annotations map[string]string
	prefix      string
	container   string
}

func (r annotationReader) lookup(key string) (string, bool) {
	if len(r.prefix)+len(key)+len(r.container) <= annotationKeyBufLen {
		var buf [annotationKeyBufLen]byte
		n := copy(buf[:], r.prefix)
		n += copy(buf[n:], key)
		n += copy(buf[n:], r.container)
		v, ok := r.annotations[string(buf[:n])]
		return v, ok
	}
	v, ok := r.annotations[r.prefix+key+r.container]
	return v, ok
}

// name renders the full annotation key for error messages (slow path only).
func (r annotationReader) name(key string) string {
	return r.prefix + key + r.container
}

// value returns the trimmed annotation value, rejecting control characters.
func (r annotationReader) value(key string) (string, bool, error) {
	raw, ok := r.lookup(key)
	if !ok {
		return "", false, nil
	}
	if HasControlChars(raw) {
		return "", true, fmt.Errorf("invalid %s: must not contain control characters", r.name(key))
	}
	return strings.TrimSpace(raw), true, nil
}

func (r annotationReader) boolValue(key string) (bool, error) {
	v, ok, err := r.value(key)
	if err != nil || !ok || v == "" {
		return false, err
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("invalid %s %q: %w", r.name(key), v, err)
	}
	return b, nil
}

// parseContainerConfig is the zero-heap-allocation fast path used by
// CreateContainer when a Pod does not opt in.
func parseContainerConfig(annotations map[string]string, prefix, containerName string) (ContainerConfig, bool, error) {
	if len(annotations) == 0 || containerName == "" {
		return ContainerConfig{}, false, nil
	}
	r := annotationReader{annotations: annotations, prefix: prefix, container: containerName}
	rawMount, ok := r.lookup(AnnotationKeyMount)
	if !ok {
		return ContainerConfig{}, false, nil
	}
	cfg, err := r.parse(rawMount)
	if err != nil {
		return ContainerConfig{}, false, err
	}
	return cfg, true, nil
}

func (r annotationReader) parse(rawMount string) (ContainerConfig, error) {
	fail := func(key string, format string, args ...any) (ContainerConfig, error) {
		return ContainerConfig{}, fmt.Errorf("invalid %s: %s", r.name(key), fmt.Sprintf(format, args...))
	}
	if HasControlChars(rawMount) {
		return fail(AnnotationKeyMount, "must not contain control characters")
	}
	mountPath := strings.TrimSpace(rawMount)
	if err := validateContainerPath(mountPath); err != nil {
		return fail(AnnotationKeyMount, "%q: %v", rawMount, err)
	}
	cfg := ContainerConfig{MountPath: cleanAbsPath(mountPath), OnDigestMismatch: DigestMismatchFail}
	if isReservedContainerMount(cfg.MountPath) {
		return fail(AnnotationKeyMount, "%q: reserved system path", rawMount)
	}

	var err error
	if cfg.BaseImage, _, err = r.value(AnnotationKeyBaseImage); err != nil {
		return ContainerConfig{}, err
	}
	if err := validateImageRef(cfg.BaseImage); err != nil {
		return fail(AnnotationKeyBaseImage, "%v", err)
	}
	if cfg.BaseDigest, _, err = r.value(AnnotationKeyBaseDigest); err != nil {
		return ContainerConfig{}, err
	}
	if err := validateDigest(cfg.BaseDigest); err != nil {
		return fail(AnnotationKeyBaseDigest, "%v", err)
	}
	if cfg.Reset, err = r.boolValue(AnnotationKeyReset); err != nil {
		return ContainerConfig{}, err
	}
	if cfg.Volatile, err = r.boolValue(AnnotationKeyVolatile); err != nil {
		return ContainerConfig{}, err
	}

	gen, _, err := r.value(AnnotationKeyResetGeneration)
	if err != nil {
		return ContainerConfig{}, err
	}
	if err := validateResetGeneration(gen); err != nil {
		return fail(AnnotationKeyResetGeneration, "%v", err)
	}
	cfg.ResetGeneration = gen

	if mismatch, _, err := r.value(AnnotationKeyOnDigestMismatch); err != nil {
		return ContainerConfig{}, err
	} else if mismatch != "" {
		if err := ValidateDigestMismatchPolicy(mismatch); err != nil {
			return fail(AnnotationKeyOnDigestMismatch, "%v", err)
		}
		cfg.OnDigestMismatch = mismatch
	}

	pct, _, err := r.value(AnnotationKeyShmSizePercent)
	if err != nil {
		return ContainerConfig{}, err
	}
	if pct != "" {
		n, convErr := strconv.Atoi(pct)
		if convErr != nil || n < 1 || n > 100 {
			return fail(AnnotationKeyShmSizePercent, "%q: must be an integer between 1 and 100", pct)
		}
		cfg.ShmSizePercent = n
	}
	if size, _, err := r.value(AnnotationKeyShmSize); err != nil {
		return ContainerConfig{}, err
	} else if size != "" {
		if cfg.ShmSizePercent > 0 {
			return fail(AnnotationKeyShmSize, "mutually exclusive with %s", r.name(AnnotationKeyShmSizePercent))
		}
		if cfg.ShmSizeBytes, err = ParseByteSize(size); err != nil {
			return fail(AnnotationKeyShmSize, "%q: %v", size, err)
		}
	}

	if raw, ok := r.lookup(AnnotationKeyEphemeralPaths); ok {
		if cfg.EphemeralPaths, err = parseCSVContainerPaths(raw, cfg.MountPath, maxEphemeralPaths); err != nil {
			return fail(AnnotationKeyEphemeralPaths, "%v", err)
		}
		for i, a := range cfg.EphemeralPaths {
			for _, b := range cfg.EphemeralPaths[i+1:] {
				if isPathWithin(a, b) || isPathWithin(b, a) {
					return fail(AnnotationKeyEphemeralPaths, "paths %q and %q must not be nested", a, b)
				}
			}
		}
	}
	if raw, ok := r.lookup(AnnotationKeyLowerMounts); ok {
		if cfg.LowerMounts, err = parseCSVContainerPaths(raw, cfg.MountPath, maxLowerMounts); err != nil {
			return fail(AnnotationKeyLowerMounts, "%v", err)
		}
		for _, lm := range cfg.LowerMounts {
			if slices.Contains(cfg.EphemeralPaths, lm) {
				return fail(AnnotationKeyEphemeralPaths, "path %q is also listed in %s", lm, r.name(AnnotationKeyLowerMounts))
			}
		}
	}

	if sub, ok, err := r.value(AnnotationKeySubDir); err != nil {
		return ContainerConfig{}, err
	} else if ok {
		if err := ValidateSubDir(sub); err != nil {
			return fail(AnnotationKeySubDir, "%q: %v", sub, err)
		}
		cfg.SubDir = sub
	}
	return cfg, nil
}

// ValidateAnnotationPrefix checks that prefix is a DNS subdomain followed by
// '/', as required for Kubernetes annotation key prefixes.
func ValidateAnnotationPrefix(prefix string) error {
	if len(prefix) < 2 || len(prefix) > maxAnnotationPrefix || prefix[len(prefix)-1] != '/' {
		return fmt.Errorf("invalid annotation prefix %q: must be a DNS subdomain ending with '/' (max %d chars)", prefix, maxAnnotationPrefix)
	}
	for label := range strings.SplitSeq(prefix[:len(prefix)-1], ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return fmt.Errorf("invalid annotation prefix %q: invalid DNS label %q", prefix, label)
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return fmt.Errorf("invalid annotation prefix %q: invalid DNS label %q", prefix, label)
			}
		}
	}
	return nil
}

// ValidateDigestMismatchPolicy accepts "", "fail", "reset", or "allow".
func ValidateDigestMismatchPolicy(policy string) error {
	switch policy {
	case "", DigestMismatchFail, DigestMismatchReset, DigestMismatchAllow:
		return nil
	default:
		return fmt.Errorf("invalid on-digest-mismatch policy %q: must be %q, %q, or %q",
			policy, DigestMismatchFail, DigestMismatchReset, DigestMismatchAllow)
	}
}

// isPathWithin reports whether child is strictly beneath parent (both clean
// absolute paths).
func isPathWithin(child, parent string) bool {
	return len(child) > len(parent) && strings.HasPrefix(child, parent) &&
		(parent == "/" || child[len(parent)] == '/')
}

func cleanAbsPath(p string) string {
	if len(p) > 1 && p[len(p)-1] != '/' && !strings.Contains(p, "/.") {
		return p
	}
	return path.Clean(p)
}

// HasControlChars reports whether s contains ASCII control characters.
func HasControlChars(s string) bool {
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
	if HasControlChars(p) {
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
	case "/", "/bin", "/boot", "/dev", "/etc", "/etc/kubernetes", "/lib", "/lib64",
		"/opt", "/proc", "/root", "/run", "/sbin", "/sys", "/usr",
		"/var", "/var/run", "/var/lib", "/var/lib/kubelet":
		return fmt.Errorf("refusing reserved host system path %q as rootdisk", clean)
	}
	if strings.HasPrefix(clean, "/proc/") ||
		strings.HasPrefix(clean, "/sys/") ||
		strings.HasPrefix(clean, "/dev/") ||
		strings.HasPrefix(clean, "/etc/kubernetes/") {
		return fmt.Errorf("refusing virtual or protected host path %q as rootdisk", clean)
	}
	return nil
}

// ValidateKubeletPodVolumePath ensures src is strictly beneath
// <kubeletDir>/pods/<podUID>/volumes/ when podUID is provided (or beneath
// <kubeletDir>/pods/ when podUID is empty).
func ValidateKubeletPodVolumePath(src, kubeletDir, podUID string) error {
	if err := validateHostPath(kubeletDir); err != nil {
		return fmt.Errorf("invalid kubelet dir %q: %w", kubeletDir, err)
	}
	cleanKubelet := cleanAbsPath(kubeletDir)
	cleanSrc := cleanAbsPath(src)
	var requiredPrefix string
	if podUID != "" {
		if HasControlChars(podUID) || strings.ContainsAny(podUID, "/\\") || podUID == "." || podUID == ".." {
			return fmt.Errorf("invalid pod UID %q", podUID)
		}
		requiredPrefix = cleanKubelet + "/pods/" + podUID + "/volumes"
	} else {
		requiredPrefix = cleanKubelet + "/pods"
	}
	if !isPathWithin(cleanSrc, requiredPrefix) {
		return fmt.Errorf("source %q must be beneath %q", cleanSrc, requiredPrefix)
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
	if HasControlChars(ref) || strings.ContainsAny(ref, " \t") {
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
	if HasControlChars(d) || strings.ContainsAny(d, " \t/\\,") {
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
	if HasControlChars(s) {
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
	if HasControlChars(gen) || strings.ContainsFunc(gen, unicode.IsSpace) {
		return fmt.Errorf("must not contain whitespace or control characters")
	}
	return nil
}

func parseCSVContainerPaths(raw, mountPath string, maxCount int) ([]string, error) {
	if HasControlChars(raw) {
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

// ValidateSubDir validates a clean relative subdirectory path (no surrounding
// whitespace) used to isolate upper/work/.meta within a shared rootdisk volume.
func ValidateSubDir(p string) error {
	switch {
	case p == "":
		return fmt.Errorf("subdir must not be empty")
	case len(p) > maxSubDirLen:
		return fmt.Errorf("subdir exceeds maximum length %d", maxSubDirLen)
	case HasControlChars(p):
		return fmt.Errorf("subdir must not contain control characters")
	case p != strings.TrimSpace(p):
		return fmt.Errorf("subdir must not have leading or trailing whitespace")
	case p[0] == '/' || p[len(p)-1] == '/':
		return fmt.Errorf("subdir must be a relative path without leading or trailing '/'")
	case strings.ContainsAny(p, ",\\:"):
		return fmt.Errorf("subdir must not contain ',', '\\', or ':'")
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("subdir must not contain empty, '.' or '..' segments")
		}
	}
	return nil
}

// ValidateAllowedPrefix validates a configured host path prefix for rootdisk
// policy allowlists.
func ValidateAllowedPrefix(p string) error {
	if HasControlChars(p) {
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
	t, p := path.Clean(target), path.Clean(prefix)
	return t == p || isPathWithin(t, p)
}
