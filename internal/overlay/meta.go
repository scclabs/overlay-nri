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

// On-disk V1 directory and metadata layout shared with overlay consumers.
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
	OwnerUID         int // < 0 means skip chown
	OwnerGID         int // < 0 means skip chown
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
}

// InspectReport summarizes persistent rootdisk state on disk.
type InspectReport struct {
	RootDisk             string         `json:"rootDisk"`
	SubDir               string         `json:"subDir,omitempty"`
	MetaPresent          bool           `json:"metaPresent"`
	Meta                 *BaseImageMeta `json:"meta,omitempty"`
	UpperExists          bool           `json:"upperExists"`
	WorkExists           bool           `json:"workExists"`
	UpperFiles           int64          `json:"upperFiles"`
	UpperDirs            int64          `json:"upperDirs"`
	UpperWhiteouts       int64          `json:"upperWhiteouts"`
	UpperBytes           int64          `json:"upperBytes"`
	UserOverlayXattrs    int64          `json:"userOverlayXattrs"`
	TrustedOverlayXattrs int64          `json:"trustedOverlayXattrs"`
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
