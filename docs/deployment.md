# Deployment & Configuration

## Prerequisites

- Kubernetes nodes running `containerd` with NRI enabled (`[plugins."io.containerd.nri.v1.nri"] disable = false`).
- Linux kernel supporting unprivileged `userxattr` OverlayFS and `openat2` (`RESOLVE_BENEATH` / `RESOLVE_NO_SYMLINKS` / `RESOLVE_IN_ROOT`).

## Helm Installation

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --version 0.1.1 \
  --namespace kube-system
```

## Values Reference

Full defaults are defined in [charts/overlay-nri/values.yaml](../charts/overlay-nri/values.yaml).

| Parameter | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/scclabs/overlay-nri` | Container image repository |
| `image.tag` | `""` | Image tag override (defaults to `.Chart.AppVersion`, i.e. `0.1.1`) |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy |
| `imagePullSecrets` | `[]` | Image pull secrets for private registries |
| `nriSocketPath` | `/var/run/nri/nri.sock` | Host path where containerd serves its NRI Unix socket |
| `hookInstallPath` | `/opt/overlay-nri/bin/overlay-nri` | Host path where the static binary is atomically installed for OCI hooks |
| `pluginName` | `overlay-nri` | NRI plugin name registered with containerd |
| `pluginIdx` | `"10"` | Two-digit NRI plugin index |
| `priorityClassName` | `system-node-critical` | PriorityClass for the DaemonSet |
| `nodeSelector` | `{}` | Node selector constraints |
| `tolerations` | `[{"operator": "Exists"}]` | DaemonSet tolerations |
| `affinity` | `{}` | Pod affinity / anti-affinity rules |
| `resources` | `10m`/`16Mi` req, `100m`/`64Mi` limit | Container resource requests and limits |

## Security Model

- **Zero network ports, zero TLS certs, zero Kubernetes API access**: `automountServiceAccountToken: false`, `enableServiceLinks: false`, and no RBAC objects are created.
- **Least-privilege DaemonSet container**: runs with `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `seccompProfile: RuntimeDefault`, `emptyDir.sizeLimit: 1Mi` on `/tmp`, and `capabilities: drop ALL, add DAC_OVERRIDE` (only needed to connect to containerd's `0700` NRI socket and atomically install the static hook binary into `/opt/overlay-nri/bin`).
- **Hardened OCI hook**: runs before `runc` applies `RuntimeDefault` Seccomp, using `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` (and `flock` locking) for rootdisk metadata and `/dev/shm` resizing, and `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` for submount migration.
