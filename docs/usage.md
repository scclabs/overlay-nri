# Usage & Pod Annotations

## Pod Annotations

All annotations live under `overlay.nri.scclabs.dev/` (configurable with `--annotation-prefix` / Helm `annotationPrefix`). Replace `<c>` with the target container name in the Pod spec:

| Annotation | Required | Example | Behavior |
|---|---|---|---|
| `overlay.nri.scclabs.dev/mount.<c>` | Yes | `/mnt/.overlay-rootdisk` | Extracts the writable PVC host path, removes it from container mounts, and injects the OCI `CreateContainer` hook to assemble a `userxattr` OverlayFS root |
| `overlay.nri.scclabs.dev/reset.<c>` | No | `"true"` | Atomically clears `upper/` and `work/` before mounting and pins the new base image/digest (increments `rebaseCount`) |
| `overlay.nri.scclabs.dev/reset-generation.<c>` | No | `"gen-2"` | Declarative reset token (max 128 chars, no whitespace/control chars). Resets `upper/` and `work/` once when non-empty `upper/` has a different stored `resetGeneration`; subsequent restarts with the same token are idempotent |
| `overlay.nri.scclabs.dev/on-digest-mismatch.<c>` | No | `"fail"` | Policy when non-empty `upper/` was created from a different base image digest: `"fail"` (default, refuse start), `"reset"` (atomic reset & re-pin), or `"allow"` (keep `upper/`, update `base-image.json`, log warning) |
| `overlay.nri.scclabs.dev/shm-size-percent.<c>` | No | `"50"` | Remounts `/dev/shm` tmpfs to `1-100%` of the container's cgroup memory limit (rounded down to 4096-byte page boundary). Skipped with a warning if no memory limit is set. **Mutually exclusive** with `shm-size.<c>` |
| `overlay.nri.scclabs.dev/shm-size.<c>` | No | `"1Gi"` | Remounts `/dev/shm` tmpfs to an explicit Kubernetes byte quantity (`Ki`/`Mi`/`Gi`/`Ti`/`Pi`, `K`/`k`/`M`/`G`/`T`/`P`, or plain bytes; min `4096`, rounded down to 4096-byte page boundary). **Mutually exclusive** with `shm-size-percent.<c>` |
| `overlay.nri.scclabs.dev/ephemeral-paths.<c>` | No | `"/tmp,/var/cache"` | Comma-separated container paths (max 32, clean abs paths, non-reserved, `!= mount.<c>`) to mount fresh `tmpfs` (`rw,nosuid,nodev,relatime`) over so scratch writes do not persist into `upper/` |
| `overlay.nri.scclabs.dev/lower-mounts.<c>` | No | `"/opt/toolchain,/opt/models"` | Comma-separated container mount paths (max 16, clean abs paths, non-reserved, `!= mount.<c>`, distinct from each other, not overlapping `ephemeral-paths.<c>`) removed from the mount table and stacked as read-only OverlayFS lower layers (`lower0:lower1:...:base`); `ro` volume mounts are allowed |
| `overlay.nri.scclabs.dev/subdir.<c>` | No | `"containers/workspace"` | Relative path (max 256 chars, no leading `/`, `.` or `..` segments, control chars, `,`, `\`, or `:`) isolating `upper/`, `work/`, and `.meta/` under `<rootdisk>/<subdir>/` so multiple containers can share one PVC |
| `overlay.nri.scclabs.dev/volatile.<c>` | No | `"true"` | Enables the Linux OverlayFS `volatile` mount option to skip `syncfs` sync barriers for higher write throughput (see [unclean shutdown caveat](#volatile-unclean-shutdown-caveat)) |
| `overlay.nri.scclabs.dev/base-image.<c>` | No | `"ubuntu:24.04"` | Optional base image name override (recommended on containerd `< 2.1` where NRI `Container.Image` is absent) |
| `overlay.nri.scclabs.dev/base-digest.<c>` | No | `"sha256:..."` | Optional immutable base digest pin in `<algo>:<hex>` format (takes precedence over NRI `Container.Image.Digest`) |

## Important Rules & Caveats

### `/dev/shm` Sizing Mutual Exclusion (`shm-size.<c>` vs `shm-size-percent.<c>`)

`overlay.nri.scclabs.dev/shm-size.<c>` and `overlay.nri.scclabs.dev/shm-size-percent.<c>` are **mutually exclusive**. If both annotations are set to non-empty values on the same container, NRI `CreateContainer` rejects container creation.

- Use `shm-size.<c>` when you want a fixed `/dev/shm` size (for example `"512Mi"` or `"2Gi"`) regardless of cgroup memory limits, or when the container has no memory limit.
- Use `shm-size-percent.<c>` when `/dev/shm` should scale as `1-100%` of `resources.limits.memory`. If `resources.limits.memory` is omitted, `overlay-nri` logs a warning and leaves kubelet's default `/dev/shm` size untouched.

### `volatile.<c>` Unclean Shutdown Caveat

Setting `overlay.nri.scclabs.dev/volatile.<c>: "true"` passes the `volatile` mount option to Linux OverlayFS, disabling sync barriers (`syncfs`) on the upper filesystem for faster metadata and write performance.

> **Warning**: Because sync barriers are disabled, an unclean node shutdown, power loss, or kernel panic while the container is running can leave `upper/` and `work/` in an inconsistent state that the kernel refuses to mount again without resetting. Recover by setting `overlay.nri.scclabs.dev/reset.<c>: "true"` or bumping `overlay.nri.scclabs.dev/reset-generation.<c>`. Only enable `volatile` when losing or resetting rootfs state on a node crash is acceptable.

### Fail-Open Protection (`OVERLAY_NRI_ACTIVE=1`)

By default (`--inject-status-env=true` / Helm `injectStatusEnv: true`), `overlay-nri` injects `OVERLAY_NRI_ACTIVE=1` into every container it handles.

If containerd is configured to fail open on NRI plugin failures, or if the `overlay-nri` DaemonSet is absent when a Pod starts, the container will boot with the raw PVC mounted at `mount.<c>` instead of a persistent `/` OverlayFS. Entrypoint scripts can guard against silent ephemeral fallback:

```sh
if [ "${OVERLAY_NRI_ACTIVE:-}" != "1" ]; then
  echo "FATAL: overlay-nri did not inject persistent rootfs (OVERLAY_NRI_ACTIVE!=1)" >&2
  exit 1
fi
```

## Examples

### Persistent Workspace with Declarative Reset & Ephemeral Scratch Paths

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: workspace-sample
  annotations:
    overlay.nri.scclabs.dev/mount.workspace: /mnt/.overlay-rootdisk
    overlay.nri.scclabs.dev/reset-generation.workspace: "gen-1"
    overlay.nri.scclabs.dev/on-digest-mismatch.workspace: "fail"
    overlay.nri.scclabs.dev/shm-size.workspace: "1Gi"
    overlay.nri.scclabs.dev/ephemeral-paths.workspace: "/tmp,/var/cache"
spec:
  containers:
    - name: workspace
      image: ubuntu:24.04
      command: ["sh", "-c", "test \"$OVERLAY_NRI_ACTIVE\" = 1 && sleep infinity"]
      resources:
        limits:
          memory: 4Gi
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: overlay-rootdisk-pvc
```

### Shared PVC (`subdir.<c>`) and Read-Only Tool Layer (`lower-mounts.<c>`)

Two containers sharing one RWO PVC under isolated subdirectories, with the `worker` container stacking a read-only toolchain PVC into its rootfs (`lowerdir`):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: multi-container-dev
  annotations:
    overlay.nri.scclabs.dev/mount.worker: /mnt/.rootdisk
    overlay.nri.scclabs.dev/subdir.worker: "containers/worker"
    overlay.nri.scclabs.dev/lower-mounts.worker: "/mnt/.layers/toolchain"
    overlay.nri.scclabs.dev/on-digest-mismatch.worker: "reset"
    overlay.nri.scclabs.dev/mount.sidecar: /mnt/.rootdisk
    overlay.nri.scclabs.dev/subdir.sidecar: "containers/sidecar"
spec:
  containers:
    - name: worker
      image: ubuntu:24.04
      command: ["sleep", "infinity"]
      volumeMounts:
        - name: shared-rootdisk
          mountPath: /mnt/.rootdisk
        - name: toolchain-layer
          mountPath: /mnt/.layers/toolchain
          readOnly: true
    - name: sidecar
      image: alpine:3.21
      command: ["sleep", "infinity"]
      volumeMounts:
        - name: shared-rootdisk
          mountPath: /mnt/.rootdisk
  volumes:
    - name: shared-rootdisk
      persistentVolumeClaim:
        claimName: pod-shared-rootdisk
    - name: toolchain-layer
      persistentVolumeClaim:
        claimName: shared-toolchain-ro
        readOnly: true
```

### Unprivileged User Namespace Pod (`hostUsers: false`, Linux `>= 6.3`)

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: workspace-userns
  annotations:
    overlay.nri.scclabs.dev/mount.workspace: /mnt/.overlay-rootdisk
    overlay.nri.scclabs.dev/shm-size-percent.workspace: "25"
spec:
  hostUsers: false
  containers:
    - name: workspace
      image: ubuntu:24.04
      command: ["sleep", "infinity"]
      resources:
        limits:
          memory: 2Gi
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.overlay-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: overlay-rootdisk-pvc
```
