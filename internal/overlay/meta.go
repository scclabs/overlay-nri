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
)

// BaseImageMeta pins the base image that upper/ was created against.
type BaseImageMeta struct {
	ImageRef       string    `json:"imageRef"`
	ImageDigest    string    `json:"imageDigest"`
	CreatedAt      time.Time `json:"createdAt"`
	RebaseCount    int       `json:"rebaseCount"`
	XattrNamespace string    `json:"xattrNamespace,omitempty"`
}

// HookOptions configures one OCI CreateContainer hook execution.
type HookOptions struct {
	RootDisk    string
	ImageRef    string
	ImageDigest string
	Reset       bool
	ShmBytes    int64
}
