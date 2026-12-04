# overlay-nri

Stateless, zero-port Kubernetes containerd NRI plugin for unprivileged persistent OverlayFS container root filesystems.

Any Pod that attaches an RWO block PVC (e.g. Ceph RBD, VAST Block, or `scclabs/loop-csi`) can opt in via Pod annotations and receive full-rootfs persistence without granting the container `CAP_SYS_ADMIN`, `CAP_MKNOD`, or `SeccompProfile: Unconfined`.

## Pod Annotations

Replace `<c>` with the target container name:

| Annotation | Required | Example | Behavior |
| --- | --- | --- | --- |
| `overlay.nri.scclabs.dev/mount.<c>` | Yes | `/mnt/.devbox-rootdisk` | Extracts the PVC host path, removes it from container mounts, and injects the OCI `CreateContainer` hook to assemble a `userxattr` OverlayFS root |
| `overlay.nri.scclabs.dev/reset.<c>` | No | `"true"` | Atomically clears `upper/` and `work/` before mounting and pins the new digest |
| `overlay.nri.scclabs.dev/shm-size-percent.<c>` | No | `"50"` | Remounts `/dev/shm` tmpfs to `1-100%` of the container's cgroup memory limit |
| `overlay.nri.scclabs.dev/base-image.<c>` | No | `ubuntu:24.04` | Optional base image name override (for containerd `< 2.1` where NRI `Container.Image` is absent) |
| `overlay.nri.scclabs.dev/base-digest.<c>` | No | `sha256:...` | Optional immutable base digest pin (takes precedence over NRI `Container.Image.Digest`) |

## Security Model

- **Zero network ports, zero TLS certs, zero K8s API access** (`automountServiceAccountToken: false`, no RBAC required).
- DaemonSet container itself runs **non-privileged** (`capabilities: drop ALL, add DAC_OVERRIDE`, `readOnlyRootFilesystem: true`) — it only connects to `/var/run/nri/nri.sock` and installs the static hook binary into `/opt/overlay-nri/bin`.
- OCI `CreateContainer` hook runs inside the container's mount namespace right before `runc` executes `pivot_root` and applies `RuntimeDefault` Seccomp, using `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` for rootdisk metadata and `openat2(RESOLVE_IN_ROOT)` for submount migration.
