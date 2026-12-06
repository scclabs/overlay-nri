# overlay-nri

`overlay-nri` (`v0.1.1`) is a stateless, zero-port Kubernetes containerd NRI plugin for unprivileged persistent OverlayFS container root filesystems.

Any Pod that attaches an RWO block PVC (e.g. Ceph RBD, VAST Block, or `scclabs/loop-csi`) can opt in via Pod annotations and receive full-rootfs persistence without granting the container `CAP_SYS_ADMIN`, `CAP_MKNOD`, or `SeccompProfile: Unconfined`.

## Core Capabilities

- **Unprivileged persistence**: Assembles a `userxattr` OverlayFS root filesystem in an OCI `CreateContainer` hook before `pivot_root` and `RuntimeDefault` Seccomp setup.
- **Zero-port, zero-RBAC DaemonSet**: Connects only to `/var/run/nri/nri.sock` with `automountServiceAccountToken: false`, `enableServiceLinks: false`, `readOnlyRootFilesystem: true`, `seccompProfile: RuntimeDefault`, and `DAC_OVERRIDE` only.
- **Fast NRI hook injection**: Performs zero disk I/O in NRI `CreateContainer` to stay well under containerd's 2s `plugin_request_timeout`.
- **Lifecycle controls**: Supports rootfs reset (`reset.<c>`), `/dev/shm` sizing (`shm-size-percent.<c>`), and base image digest pinning (`base-digest.<c>`).
- **Hardened mount handling**: Uses `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` for `.meta/base-image.json` and `/dev/shm`, and `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` to preserve submounts.

## Quick Start

### 1. Install the DaemonSet

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --version 0.1.1 \
  --namespace kube-system
```

### 2. Enable on a Pod Container

Mount an RWO PVC inside the container (e.g. `/mnt/.devbox-rootdisk`) and add Pod annotations for container `<c>` (full annotation table in [docs/usage.md](docs/usage.md)):

```yaml
metadata:
  annotations:
    overlay.nri.scclabs.dev/mount.devbox: /mnt/.devbox-rootdisk
    overlay.nri.scclabs.dev/shm-size-percent.devbox: "50"
```

## Documentation

| Document | Contents |
|---|---|
| [docs/architecture.md](docs/architecture.md) | Two-stage NRI + OCI hook lifecycle, `.meta/base-image.json` layout, base image resolution |
| [docs/deployment.md](docs/deployment.md) | Prerequisites, Helm installation, `values.yaml` parameters, and security model |
| [docs/usage.md](docs/usage.md) | Pod annotation reference (`mount`, `reset`, `shm-size-percent`, `base-image`, `base-digest`) and examples |
| [docs/development.md](docs/development.md) | Local `make` targets, CI checks, and release workflow |

## License

Apache License 2.0
