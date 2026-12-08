# Deployment & Configuration

## Prerequisites

- Kubernetes nodes running `containerd` (`[plugins."io.containerd.nri.v1.nri"] disable = false`) or `CRI-O` with NRI enabled.
- Linux kernel `>= 5.11` supporting unprivileged `userxattr` OverlayFS and `openat2` (`RESOLVE_BENEATH` / `RESOLVE_NO_SYMLINKS` / `RESOLVE_IN_ROOT`), with `d_type` (`ftype=1`) and `user.*` xattrs on the underlying PVC filesystem.
- Linux kernel `>= 6.3` when using Kubernetes User Namespaces (`hostUsers: false`).

## Helm Installation

### Default Zero-Port Installation

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --version 0.3.0 \
  --namespace kube-system
```

### Opt-In Prometheus Metrics & Policy Guardrails

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --version 0.3.0 \
  --namespace kube-system \
  --set metrics.enabled=true \
  --set metrics.serviceMonitor.enabled=true \
  --set policy.allowedRootdiskPrefixes[0]=/var/lib/kubelet/pods/ \
  --set policy.excludedNamespaces[0]=kube-system
```

## Values Reference

Full defaults are defined in [charts/overlay-nri/values.yaml](../charts/overlay-nri/values.yaml).

| Parameter | Default | Description |
|---|---|---|
| `image.repository` | `ghcr.io/scclabs/overlay-nri` | Container image repository |
| `image.tag` | `""` | Image tag override (defaults to `.Chart.AppVersion`, i.e. `0.3.0`) |
| `image.digest` | `""` | Optional immutable image digest (`sha256:...`); when set, renders `<repository>@<digest>` |
| `image.pullPolicy` | `IfNotPresent` | Image pull policy |
| `imagePullSecrets` | `[]` | Image pull secrets for private registries |
| `nriSocketPath` | `/var/run/nri/nri.sock` | Host path where containerd or CRI-O serves its NRI Unix socket |
| `hookInstallPath` | `/opt/overlay-nri/bin/overlay-nri` | Host path where the static binary is atomically installed for OCI hooks |
| `pluginName` | `overlay-nri` | NRI plugin name registered with the container runtime |
| `pluginIdx` | `"10"` | Two-digit NRI plugin index |
| `annotationPrefix` | `"overlay.nri.scclabs.dev/"` | Pod annotation key prefix (`--annotation-prefix`); must be a DNS subdomain ending with `/` |
| `hookTimeout` | `"30s"` | Timeout applied to the injected OCI `CreateContainer` hook (`--hook-timeout`, rounded up to whole seconds, max `1h`); reset-trash cleanup is capped at half of it |
| `injectStatusEnv` | `true` | Inject `OVERLAY_NRI_ACTIVE=1` into containers processed by `overlay-nri` |
| `logging.level` | `"info"` | Daemon log level (`debug`, `info`, `warn`, `error`) |
| `logging.format` | `"text"` | Daemon structured log format (`text` or `json`) |
| `policy.allowedRootdiskPrefixes` | `[]` | Allowed host path prefixes for rootdisk and `lower-mounts` sources (empty allows any non-reserved host path) |
| `policy.allowedNamespaces` | `[]` | Allowlist of Pod namespaces permitted to opt in (empty allows all non-excluded namespaces) |
| `policy.excludedNamespaces` | `[]` | Denylist of Pod namespaces blocked from opting in (takes precedence over `allowedNamespaces`) |
| `metrics.enabled` | `false` | Enable `/metrics` HTTP listener, container `metrics` port, and ClusterIP `Service` |
| `metrics.bindAddress` | `"0.0.0.0"` | Bind address for `--metrics-addr` when `metrics.enabled=true` |
| `metrics.port` | `9090` | Port for `--metrics-addr`, container `metrics` port, and `Service` |
| `metrics.serviceMonitor.enabled` | `false` | Create a `monitoring.coreos.com/v1` `ServiceMonitor` (requires `metrics.enabled=true`) |
| `metrics.serviceMonitor.interval` | `"30s"` | Prometheus scrape interval on `ServiceMonitor` |
| `metrics.serviceMonitor.labels` | `{}` | Extra metadata labels on `ServiceMonitor` (e.g. `release: prometheus`) |
| `serviceAccount.create` | `false` | Create a `ServiceAccount` (`automountServiceAccountToken: false`) |
| `serviceAccount.name` | `""` | Explicit `ServiceAccount` name to use or create |
| `serviceAccount.annotations` | `{}` | Annotations for the created `ServiceAccount` |
| `updateStrategy` | `RollingUpdate (maxUnavailable: 1)` | DaemonSet `spec.updateStrategy` |
| `priorityClassName` | `system-node-critical` | PriorityClass for the DaemonSet |
| `podAnnotations` | `{}` | Extra annotations on DaemonSet Pods |
| `podLabels` | `{}` | Extra labels on DaemonSet Pods |
| `nodeSelector` | `{}` | Node selector constraints |
| `tolerations` | `[{"operator": "Exists"}]` | DaemonSet tolerations |
| `affinity` | `{}` | Pod affinity / anti-affinity rules |
| `resources` | `10m`/`16Mi` req, `100m`/`64Mi` limit | Container resource requests and limits |
| `extraArgs` | `[]` | Additional CLI flags appended to DaemonSet container `args` |
| `extraEnv` | `[]` | Additional environment variables on the DaemonSet container |

## Daemon CLI Flags

When running the `overlay-nri` binary directly in daemon mode:

| Flag | Description |
|---|---|
| `--socket-path` | Path to containerd / CRI-O NRI Unix socket (default `/var/run/nri/nri.sock`) |
| `--hook-path` | Host path where the static binary is installed for OCI hooks (default `/opt/overlay-nri/bin/overlay-nri`) |
| `--ready-file` | Local readiness file written while connected to NRI (default `/tmp/overlay-nri.ready`) |
| `--live-file` | Local file the daemon holds an exclusive `flock` on for its whole lifetime (default `/tmp/overlay-nri.live`; must differ from `--ready-file`) |
| `--plugin-name` | NRI plugin name (default `overlay-nri`) |
| `--plugin-idx` | Two-digit NRI plugin index (default `10`) |
| `--annotation-prefix` | Pod annotation key prefix (default `overlay.nri.scclabs.dev/`) |
| `--hook-timeout` | Timeout applied to injected OCI `CreateContainer` hooks, rounded up to whole seconds (default `30s`, `0` = none, max `1h`) |
| `--inject-status-env` | Inject `OVERLAY_NRI_ACTIVE=1` into containers processed by `overlay-nri` (default `true`) |
| `--log-level` | Structured log verbosity level (`debug`, `info`, `warn`, `error`; default `info`) |
| `--log-format` | Structured log and `--preflight` output format (`text` or `json`; default `text`) |
| `--allowed-rootdisk-prefixes` | Comma-separated host path prefixes allowed for rootdisk and `lower-mounts` sources (directory-boundary matched) |
| `--allowed-namespaces` | Comma-separated allowlist of namespaces permitted to opt in |
| `--excluded-namespaces` | Comma-separated denylist of namespaces rejected on opt-in |
| `--metrics-addr` | HTTP listen address for Prometheus `/metrics`, `/healthz`, and `/readyz` (disabled when empty; e.g. `0.0.0.0:9090`) |
| `--version` | Print binary version and exit |

When `--metrics-addr` is enabled, `/metrics` exposes `overlay_nri_build_info`, `overlay_nri_connected`, `overlay_nri_reconnects_total`, `overlay_nri_create_container_total`, and `overlay_nri_create_container_duration_seconds`, while `/healthz` and `/readyz` expose HTTP liveness and readiness status (`503` when failing). The listener is a minimal built-in HTTP/1.1 responder rather than `net/http`: `GET`/`HEAD` only, at most 16 concurrent connections, a 5s deadline, a 4 KiB request head, and one request per connection.

The OCI hook mode additionally accepts `--cleanup-budget` (default `5s`), the maximum time spent deleting reset trash before the container starts; the NRI plugin sets it automatically to at most half of `--hook-timeout`.

## Health Probes: `--liveness` vs `--health-check`

The DaemonSet separates liveness and readiness checks so transient containerd/CRI-O restarts do not cause kubelet to kill and restart the DaemonSet Pod:

- **Liveness (`--liveness --live-file=<path> --hook-path=<path>`)**: Probes the daemon's exclusive `flock` on `--live-file` with a non-blocking shared lock (the kernel drops the lock the instant the daemon exits, including on `SIGKILL` or OOM, so no timers or disk writes are involved) and verifies that the installed OCI hook binary at `--hook-path` is present and valid. Configured on `livenessProbe` (`initialDelaySeconds: 5`, `periodSeconds: 15`, `timeoutSeconds: 2`, `failureThreshold: 3`).
- **Readiness (`--health-check --socket-path=<sock> --hook-path=<path>`)**: Verifies the NRI readiness file (`--ready-file`, a regular file, not a symlink), that `--socket-path` exists as a Unix socket, and that `--hook-path` is valid. Configured on `readinessProbe` (`initialDelaySeconds: 2`, `periodSeconds: 10`, `timeoutSeconds: 2`, `failureThreshold: 3`).

## Diagnostic Commands

The same `overlay-nri` binary provides standalone diagnostic subcommands for node verification and rootdisk inspection:

### Node Preflight Check (`--preflight`)

Checks kernel and runtime prerequisites on a host and prints human-readable status lines by default (or a JSON report with `ok`, `kernel`, and `checks` when `--log-format=json` is passed):

```bash
overlay-nri --preflight \
  --socket-path=/var/run/nri/nri.sock \
  --hook-path=/opt/overlay-nri/bin/overlay-nri \
  --log-format=json
```

Checks include `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)`, kernel version (`>= 5.11` for `userxattr`, noting `>= 6.3` for `hostUsers: false`), `overlay` in `/proc/filesystems`, `userxattr` OverlayFS mount probe (gracefully skipped when lacking `CAP_SYS_ADMIN`), NRI socket presence, and hook binary path/writability.

### Read-Only Rootdisk Inspection (`--inspect`)

Inspects an existing rootdisk (or an isolated `subdir`) strictly read-only via `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` and emits a JSON summary of `.meta/base-image.json`, `upper/` / `work/` presence, file/directory/whiteout counts, byte usage, `user.overlay.*` xattr count, and the number of pending `.reset-trash-*` directories (`resetTrash`). A missing `subdir` is reported, never created:

```bash
overlay-nri --inspect --rootdisk=/var/lib/kubelet/pods/<uid>/volumes/kubernetes.io~csi/<pv>/mount
overlay-nri --inspect --rootdisk=/mnt/shared-pvc --subdir=containers/workspace
```

## Security Model

- **Zero network ports and zero RBAC by default**: With default values (`metrics.enabled: false`, `serviceAccount.create: false`), the chart exposes zero container ports, creates zero `Service`/`ServiceMonitor`/`ServiceAccount` objects, and sets `automountServiceAccountToken: false` and `enableServiceLinks: false`. Even when `metrics.enabled: true` is opted into, no Kubernetes API permissions are requested and `automountServiceAccountToken: false` remains enforced.
- **Least-privilege DaemonSet container**: runs with `allowPrivilegeEscalation: false`, `readOnlyRootFilesystem: true`, `seccompProfile: RuntimeDefault`, `emptyDir.sizeLimit: 1Mi` on `/tmp`, and `capabilities: drop ALL, add DAC_OVERRIDE` (only needed to connect to containerd's `0700` NRI socket and atomically install the static hook binary into `/opt/overlay-nri/bin`). Every file the daemon creates or probes (hook binary, ready and live files) is opened relative to a directory descriptor with `O_NOFOLLOW`, so planted symlinks are refused.
- **Hardened OCI hook**: runs before `runc` applies `RuntimeDefault` Seccomp, using `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` (and `flock` locking) for rootdisk metadata, subdirs, and `/dev/shm` resizing, and `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` for submount migration.
