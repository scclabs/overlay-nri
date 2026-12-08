# overlay-nri

`overlay-nri` (`v0.3.0`) is a stateless containerd / CRI-O NRI plugin for unprivileged persistent OverlayFS container root filesystems. By default, it runs with zero network ports and zero Kubernetes API RBAC.

Any Pod that attaches an RWO block PVC (e.g. Ceph RBD or VAST Block) can opt in via Pod annotations and receive full-rootfs persistence without granting the container `CAP_SYS_ADMIN`, `CAP_MKNOD`, or `SeccompProfile: Unconfined`.

## Core Capabilities

- **Unprivileged persistence**: Assembles a `userxattr` OverlayFS root filesystem in an OCI `CreateContainer` hook before `pivot_root` and `RuntimeDefault` Seccomp setup. Supports Kubernetes User Namespaces (`hostUsers: false` on Linux `>= 6.3`) and both `containerd` and `CRI-O`.
- **Zero-port, zero-RBAC DaemonSet by default**: Connects only to `/var/run/nri/nri.sock` with `automountServiceAccountToken: false`, `enableServiceLinks: false`, `readOnlyRootFilesystem: true`, `seccompProfile: RuntimeDefault`, and `DAC_OVERRIDE` only. Optional Prometheus `/metrics` (served by a minimal, bounded built-in responder; the binary does not link `net/http`), ClusterIP `Service`, and `ServiceMonitor` are disabled by default.
- **Fast NRI hook injection & fail-open guard**: Performs zero disk I/O in NRI `CreateContainer` to stay well under containerd's 2s `plugin_request_timeout`, and injects `OVERLAY_NRI_ACTIVE=1` (configurable) so workloads can detect whether overlay injection ran.
- **Lifecycle, layout & performance controls**: Supports declarative `reset-generation.<c>`, `reset.<c>`, `on-digest-mismatch.<c>`, `subdir.<c>` sharing on a single PVC, read-only `lower-mounts.<c>` stacking, `ephemeral-paths.<c>` tmpfs overlays, `/dev/shm` sizing (`shm-size.<c>` or `shm-size-percent.<c>`), `volatile.<c>` mount option, and base image/digest pinning (`base-image.<c>`, `base-digest.<c>`).
- **Configurable annotation prefix**: `--annotation-prefix` (Helm `annotationPrefix`, default `overlay.nri.scclabs.dev/`) lets platforms namespace the opt-in annotations.
- **Policy guardrails & diagnostics**: Supports rootdisk prefix allowlists (`--allowed-rootdisk-prefixes`) and namespace allow/exclude policies, plus `--preflight` and `--inspect` CLI diagnostics.
- **Hardened mount handling**: Uses `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` for rootdisk metadata, subdirs, and `/dev/shm`, `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` to preserve submounts, and crash-safe rename-first `O(1)` resets under `flock` whose trash deletion is bounded by `--cleanup-budget` and resumed on later starts.

## Quick Start

### 1. Install the DaemonSet

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --version 0.3.0 \
  --namespace kube-system
```

### 2. Enable on a Pod Container

Mount an RWO PVC inside the container (e.g. `/mnt/.overlay-rootdisk`) and add Pod annotations for container `<c>` (full annotation table in [docs/usage.md](docs/usage.md)):

```yaml
metadata:
  annotations:
    overlay.nri.scclabs.dev/mount.workspace: /mnt/.overlay-rootdisk
    overlay.nri.scclabs.dev/shm-size.workspace: "1Gi"
    overlay.nri.scclabs.dev/ephemeral-paths.workspace: "/tmp,/var/cache"
```

## Documentation

| Document | Contents |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Two-stage NRI + OCI hook lifecycle, multi-layer `lowerdir`, `subdir` layout, crash-safe reset, User Namespaces, CRI-O compatibility |
| [docs/deployment.md](docs/deployment.md) | Prerequisites, Helm installation, `values.yaml` reference, daemon CLI flags, health probes, `--preflight`/`--inspect`, and security model |
| [docs/usage.md](docs/usage.md) | Complete Pod annotation reference, mutual-exclusion rules, `volatile` caveats, `OVERLAY_NRI_ACTIVE=1` fail-open protection, and examples |
| [docs/development.md](docs/development.md) | Local `make` targets, CI checks, and release workflow |

## License

Apache License 2.0
