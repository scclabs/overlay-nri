# Architecture & Lifecycle

`overlay-nri` is a stateless, zero-port Kubernetes containerd NRI plugin that assembles persistent `userxattr` OverlayFS container root filesystems using an attached RWO block PVC (such as `scclabs/loop-csi`, Ceph RBD, or VAST Block) without granting the workload container `CAP_SYS_ADMIN`, `CAP_MKNOD`, or `SeccompProfile: Unconfined`.

## Two-Stage Execution Model

1. **NRI `CreateContainer` Stub (`--socket-path=/var/run/nri/nri.sock`)**:
   - Subscribes exclusively to `CreateContainer` events.
   - Performs zero disk I/O so it always completes well below containerd's 2s `plugin_request_timeout`.
   - Reads `overlay.nri.scclabs.dev/*` Pod annotations, locates the rootdisk volume mount in `Container.Mounts`, removes the raw rootdisk mount from the container's visible mount table, and injects an OCI `CreateContainer` hook pointing to the static host binary (`--hook-path=/opt/overlay-nri/bin/overlay-nri`).
2. **OCI `CreateContainer` Hook (`--oci-hook`)**:
   - Invoked by `runc` inside the container's mount namespace right before `pivot_root` and `RuntimeDefault` Seccomp setup.
   - Validates/pins the rootdisk metadata directory (`.meta/base-image.json`) and clears `upper/` and `work/` when `reset.<c>: "true"`.
   - Optionally resizes `/dev/shm` tmpfs (`shm-size-percent.<c>`) using `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS | RESOLVE_NO_MAGICLINKS)`.
   - Mounts a `userxattr` OverlayFS over the container's pristine image `lowerdir`, moves direct child mounts (GPU driver mounts, Pod volumes) into the merged root via `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` and `MS_MOVE`, and stacks the merged root onto `rootfs`.

## Rootdisk On-Disk Layout

```text
<rootdisk>/
├── upper/                  # Persistent writable OverlayFS upperdir
├── work/                   # OverlayFS workdir
└── .meta/
    └── base-image.json     # Pinned imageRef, imageDigest, createdAt, rebaseCount, xattrNamespace
```

## Base Image Resolution

Base image reference and digest are resolved in priority order:

1. Pod annotations `overlay.nri.scclabs.dev/base-image.<c>` and `overlay.nri.scclabs.dev/base-digest.<c>` (recommended on containerd `< 2.1` where NRI `Container.Image` is absent).
2. NRI `Container.Image` fields (`Name` / `Digest`).
3. CRI container annotation `io.kubernetes.cri.image-name`.
