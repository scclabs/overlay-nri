# Usage & Pod Annotations

## Pod Annotations

Replace `<c>` with the target container name:

| Annotation | Required | Example | Behavior |
|---|---|---|---|
| `overlay.nri.scclabs.dev/mount.<c>` | Yes | `/mnt/.devbox-rootdisk` | Extracts the PVC host path, removes it from container mounts, and injects the OCI `CreateContainer` hook to assemble a `userxattr` OverlayFS root |
| `overlay.nri.scclabs.dev/reset.<c>` | No | `"true"` | Clears `upper/` and `work/` before mounting and atomically pins the new digest |
| `overlay.nri.scclabs.dev/shm-size-percent.<c>` | No | `"50"` | Remounts `/dev/shm` tmpfs to `1-100%` of the container's cgroup memory limit |
| `overlay.nri.scclabs.dev/base-image.<c>` | No | `ubuntu:24.04` | Optional base image name override (for containerd `< 2.1` where NRI `Container.Image` is absent) |
| `overlay.nri.scclabs.dev/base-digest.<c>` | No | `sha256:...` | Optional immutable base digest pin (takes precedence over NRI `Container.Image.Digest`) |

## Example Pod

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: devbox-sample
  annotations:
    overlay.nri.scclabs.dev/mount.devbox: /mnt/.devbox-rootdisk
    overlay.nri.scclabs.dev/shm-size-percent.devbox: "50"
spec:
  containers:
    - name: devbox
      image: ubuntu:24.04
      command: ["sleep", "infinity"]
      resources:
        limits:
          memory: 4Gi
      volumeMounts:
        - name: rootdisk
          mountPath: /mnt/.devbox-rootdisk
  volumes:
    - name: rootdisk
      persistentVolumeClaim:
        claimName: devbox-rootdisk-pvc
```
