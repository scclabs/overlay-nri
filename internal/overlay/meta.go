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

import "time"

// On-disk V1 directory and metadata layout.
const (
	UpperDir           = "upper"
	WorkDir            = "work"
	MetaDir            = ".meta"
	BaseImageFile      = "base-image.json"
	XattrNamespaceUser = "user"

	// DigestMismatchFail, DigestMismatchReset, and DigestMismatchAllow define
	// how non-empty upper/ is handled when the pinned base image digest differs.
	DigestMismatchFail  = "fail"
	DigestMismatchReset = "reset"
	DigestMismatchAllow = "allow"
)

// Shared defaults used by the library, the CLI, the Helm chart, and the docs.
const (
	// DefaultAnnotationPrefix namespaces all Pod annotations consumed by overlay-nri.
	DefaultAnnotationPrefix = "overlay.nri.scclabs.dev/"

	// DefaultHookPath is where the DaemonSet installs the static binary on the
	// host so runc can invoke it as an OCI CreateContainer hook.
	DefaultHookPath = "/opt/overlay-nri/bin/overlay-nri"

	// DefaultKubeletDir is the default host kubelet root directory used to
	// constrain rootdisk and lower-mount volume paths to Pod volumes.
	DefaultKubeletDir = "/var/lib/kubelet"

	// DefaultHookTimeout is the OCI hook timeout injected by the plugin.
	DefaultHookTimeout = 30 * time.Second

	// MaxHookTimeout bounds the configurable OCI hook timeout.
	MaxHookTimeout = time.Hour

	// DefaultCleanupBudget bounds how long the OCI hook spends deleting
	// reset trash before letting the container start; the remainder is reclaimed
	// on later mounts and is never visible inside the container.
	DefaultCleanupBudget = 5 * time.Second

	// HookEnvPath is the only environment variable passed to the OCI hook.
	HookEnvPath = "PATH=/usr/sbin:/usr/bin:/sbin:/bin"
)

// BaseImageMeta pins the base image that upper/ was created against.
type BaseImageMeta struct {
	ImageRef        string    `json:"imageRef"`
	ImageDigest     string    `json:"imageDigest"`
	CreatedAt       time.Time `json:"createdAt"`
	RebaseCount     int       `json:"rebaseCount"`
	ResetGeneration string    `json:"resetGeneration,omitempty"`
	XattrNamespace  string    `json:"xattrNamespace,omitempty"`
}

// PrepareOptions configures rootdisk metadata validation, reset, and ownership.
type PrepareOptions struct {
	SubDir           string
	ImageRef         string
	ImageDigest      string
	Reset            bool
	ResetGeneration  string
	OnDigestMismatch string
	// OwnerUID/OwnerGID are the host IDs container root maps to under a user
	// namespace. A value <= 0 leaves that side of upper/'s ownership unchanged.
	OwnerUID int
	OwnerGID int
	// CleanupBudget bounds synchronous deletion of reset trash. Zero means
	// delete everything before returning.
	CleanupBudget time.Duration
}

// HookOptions configures one OCI CreateContainer hook execution.
type HookOptions struct {
	RootDisk         string
	SubDir           string
	LowerDirs        []string
	ImageRef         string
	ImageDigest      string
	Reset            bool
	ResetGeneration  string
	OnDigestMismatch string
	ShmBytes         int64
	Volatile         bool
	AllowEmptyDir    bool
	CleanupBudget    time.Duration
}

// InspectReport summarizes persistent rootdisk state on disk.
type InspectReport struct {
	RootDisk          string         `json:"rootDisk"`
	SubDir            string         `json:"subDir,omitempty"`
	MetaPresent       bool           `json:"metaPresent"`
	Meta              *BaseImageMeta `json:"meta,omitempty"`
	UpperExists       bool           `json:"upperExists"`
	WorkExists        bool           `json:"workExists"`
	UpperFiles        int64          `json:"upperFiles"`
	UpperDirs         int64          `json:"upperDirs"`
	UpperWhiteouts    int64          `json:"upperWhiteouts"`
	UpperBytes        int64          `json:"upperBytes"`
	UserOverlayXattrs int64          `json:"userOverlayXattrs"`
	ResetTrash        int64          `json:"resetTrash"`
}

// PreflightCheck represents one host readiness check.
type PreflightCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// PreflightReport summarizes host kernel, OverlayFS, and runtime readiness.
type PreflightReport struct {
	OK     bool             `json:"ok"`
	Kernel string           `json:"kernel"`
	Checks []PreflightCheck `json:"checks"`
}
