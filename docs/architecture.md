# Architecture & Lifecycle

`overlay-nri` is a stateless Kubernetes containerd / CRI-O NRI plugin that assembles persistent `userxattr` OverlayFS container root filesystems using an attached RWO block PVC (such as Ceph RBD or VAST Block) without granting the workload container `CAP_SYS_ADMIN`, `CAP_MKNOD`, or `SeccompProfile: Unconfined`.

## Two-Stage Execution Model

1. **NRI `CreateContainer` Stub (`--socket-path=/var/run/nri/nri.sock`)**:
   - Subscribes exclusively to `CreateContainer` events.
   - Performs zero disk I/O (and preserves a zero-heap-allocation fast path for Pods that do not opt in) so it always completes well below containerd's 2s `plugin_request_timeout`.
   - Recognizes annotations under `--annotation-prefix` (default `overlay.nri.scclabs.dev/`).
   - Enforces optional cluster policies (compiled once at startup into hash sets and prefix lists) (`--allowed-namespaces`, `--excluded-namespaces`, `--allowed-rootdisk-prefixes`) against opted-in containers, validating both `mount.<c>` and all `lower-mounts.<c>` host source paths.
   - Removes the raw `mount.<c>` rootdisk mount and any `lower-mounts.<c>` mounts from the container's visible mount table, adds fresh `tmpfs` mounts for `ephemeral-paths.<c>` (skipping paths already mounted in the container spec), injects `OVERLAY_NRI_ACTIVE=1` (when `--inject-status-env=true`), and injects an OCI `CreateContainer` hook (with a fixed minimal `PATH` environment and `--hook-timeout` rounded up to whole seconds; the hook's `--cleanup-budget` is capped at half of that timeout) pointing to the static host binary (`--hook-path=/opt/overlay-nri/bin/overlay-nri`).
2. **OCI `CreateContainer` Hook (`--oci-hook`)**:
   - Invoked by `runc` (or compatible OCI runtime) inside the container's mount namespace right before `pivot_root` and `RuntimeDefault` Seccomp setup.
   - Parses bundle `config.json` for `root.path` and `linux.uidMappings` / `linux.gidMappings` (to detect `hostUsers: false` user namespaces).
   - Validates/pins or atomically resets `.meta/base-image.json` under an exclusive `flock` (honoring `reset.<c>`, `reset-generation.<c>`, and `on-digest-mismatch.<c>`).
   - Optionally resizes `/dev/shm` tmpfs (`--shm-bytes`) using `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS | RESOLVE_NO_MAGICLINKS)`.
   - Assembles the read-only `lowerdir` stack (optional `--lower-dir` layers plus pristine container base rootfs), mounts `userxattr` OverlayFS (with optional `volatile`), moves direct child mounts (GPU driver mounts, Pod volumes, `ephemeral-paths` tmpfs) into `merged` via `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` and `MS_MOVE`, and stacks `merged` onto `rootfs`.

## Rootdisk On-Disk & Subdir Layout

When `overlay.nri.scclabs.dev/subdir.<c>` is unset, overlay state lives directly under `<rootdisk>/`. When `subdir.<c>` is set (e.g. `containers/workspace`), state is isolated under `<rootdisk>/<subdir>/`:

```text
<rootdisk>/
└── [<subdir>/]
    ├── upper/                  # Persistent writable OverlayFS upperdir (0755, owned by the mapped root)
    ├── work/                   # OverlayFS workdir (0700)
    └── .meta/                  # Metadata and lock directory (0700)
        └── base-image.json     # 0600: pinned imageRef, imageDigest, resetGeneration, createdAt, rebaseCount, xattrNamespace ("user")
```

To prevent symlink escapes from inside an untrusted PVC rootdisk, every path segment in `subdir.<c>` is validated (clean relative path, max 256 chars, no `.`/`..`, control chars, `,`, `\`, or `:`) and traversed/created component-by-component with `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)`.

## Multi-Layer `lowerdir` Assembly

When `overlay.nri.scclabs.dev/lower-mounts.<c>` is specified, the NRI plugin extracts each matching volume mount's host source path (read-only `ro` mounts are permitted), removes it from the container's visible mount list, and passes repeatable `--lower-dir=<host-path>` flags in order to the OCI hook.

Inside the hook's private `tmpfs` staging directory (`.overlay-nri-stage`):

1. The pristine container image rootfs is bind-mounted non-recursively and remounted read-only at `<stage>/lower` (excluding `/proc`, `/dev`, `/sys`, `/etc/hosts`, and submounts).
2. Each `--lower-dir` is validated, opened `O_PATH`, and checked to be distinct (by device/inode) from every other lower layer and from the rootdisk target **before** any reset can run, then bind-mounted and remounted read-only (`MS_BIND|MS_REMOUNT|MS_RDONLY`) at `<stage>/lower-extra-<i>`.
3. OverlayFS is mounted with:

   ```text
   lowerdir=<extra0>:<extra1>:...:<base>,upperdir=<target>/upper,workdir=<target>/work,metacopy=off,index=off,redirect_dir=nofollow,userxattr[,volatile]
   ```

   Paths are escaped for `\`, `,`, and `:`. Because OverlayFS searches `lowerdir` left-to-right, `extra0` takes precedence over `extra1`, which takes precedence over the base image `<base>`, while `upper/` captures all runtime writes without mutating any lower layer.

## `reset-generation`, Digest Mismatch & Crash-Safe Rename-First Reset

### Triggering Resets and Digest Policy

Under exclusive `flock` on `.meta/`, `PrepareRootDisk` evaluates:

1. **Explicit or declarative reset**: Resets if `reset.<c>: "true"`, OR if `reset-generation.<c>` is non-empty, `upper/` is non-empty, and `.meta/base-image.json` is absent or has a different `resetGeneration`. Once reset, `.meta/base-image.json` records the new `resetGeneration` so subsequent restarts with the same token are no-ops.
2. **Digest mismatch (`on-digest-mismatch.<c>`)**: When `upper/` is non-empty and the resolved image digest differs from `base-image.json`:
   - `"fail"` (default): Refuses container startup with a mismatch error.
   - `"reset"`: Executes an atomic reset, increments `rebaseCount`, and pins the new digest and `resetGeneration`.
   - `"allow"`: Preserves `upper/`, updates `base-image.json` with the new digest/ref and incremented `rebaseCount`, and logs a warning to `stderr`.

### Crash-Safe Rename-First Atomic Reset

Rather than deleting `upper/` and `work/` in-place (which would leave half-deleted state if a node crashes or loses power mid-reset), resets follow a rename-first sequence:

1. On lock acquisition, sweep any leftover `.base-image.json.*.tmp` files in `.meta/`.
2. Atomically `renameat` existing `upper` and `work` directories to unique `.reset-trash-<pid>.<seq>.<dir>` names in the same target directory. This is `O(1)` regardless of how many files `upper/` holds.
3. Create fresh `upper/` and `work/` directories (applying User Namespace UID/GID `fchown` when mapped).
4. Atomically write the new `.meta/base-image.json` (via exclusive temp file + `fsync` + `renameat` + directory `fsync`).
5. Delete `.reset-trash-*` (including trash left by earlier interrupted or budget-limited resets) with an iterative `getdents64` engine that resolves every component with `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)`, keeps at most 32 directory descriptors open at any depth, and stops when `--cleanup-budget` (default `5s`, at most half the hook timeout) is spent. Remaining trash is reported by `--inspect` as `resetTrash` and swept on the next container start, so a huge `upper/` never blocks startup past the hook timeout.

## User Namespaces (`hostUsers: false`, Linux `>= 6.3`)

For Pods configured with `hostUsers: false`, the OCI hook parses `linux.uidMappings` and `linux.gidMappings` from the bundle `config.json`. When container UID/GID `0` maps to a non-zero host UID/GID, the hook passes those mapped host IDs to `PrepareRootDisk`, which `fchown`s the created/reset `upper/` directory accordingly so unprivileged root inside the user namespace owns the OverlayFS upper layer.

Kernel requirements:
- `userxattr` OverlayFS requires **Linux `>= 5.11`**.
- `userxattr` OverlayFS inside a user namespace (`hostUsers: false`) requires **Linux `>= 6.3`**.
- The underlying PVC filesystem must support `d_type` (`ftype=1`) and `user.*` extended attributes. Rootdisks whose metadata records `xattrNamespace: "trusted"` (pre-`userxattr` layouts) are refused; wipe or recreate such volumes.

## Base Image Resolution & CRI-O Compatibility

Base image reference and digest are resolved in priority order:

1. Pod annotations `overlay.nri.scclabs.dev/base-image.<c>` and `overlay.nri.scclabs.dev/base-digest.<c>` (recommended on containerd `< 2.1` where NRI `Container.Image` is absent).
2. NRI `Container.Image` fields (`Name` / `Digest`).
3. CRI container annotations, checked in order:
   - `io.kubernetes.cri.image-name` (containerd)
   - `io.kubernetes.cri-o.ImageName` (CRI-O)
   - `io.kubernetes.cri-o.ImageRef` (CRI-O)
4. If the resolved `imageRef` contains an embedded `@<algo>:<hex>` digest (or a CRI-O `ImageRef` is a bare `sha256:`/`sha512:` digest) and `imageDigest` is still empty, the digest is extracted automatically. Every resolved digest is validated; a malformed one rejects the container instead of being ignored.

## Submount Migration

The hook reads `/proc/self/mountinfo` once and selects only the *visible* direct child mounts of `rootfs`: a mount shadowed by a later mount on the same or a parent path (for example `/var/cache` underneath a later `/var` mount) is skipped, and nested mounts follow their parent when it moves. Each selected mount is moved into `merged` with `MS_MOVE` via `/proc/self/fd`, and the private staging `tmpfs` is capped at `size=64k,nr_inodes=64`.
