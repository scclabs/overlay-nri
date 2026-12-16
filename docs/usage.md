# 使用说明与 Pod 注解

## Pod 注解

所有注解默认位于 `overlay.nri.scclabs.dev/` 前缀下（可通过 `--annotation-prefix` 或 Helm 的 `annotationPrefix` 自定义）。将 `<c>` 替换为 Pod spec 中的目标容器名称：

| 注解 | 必填 | 示例 | 行为说明 |
|---|---|---|---|
| `overlay.nri.scclabs.dev/mount.<c>` | 是 | `/mnt/.overlay-rootdisk` | 提取可写 PVC 的宿主机路径，将其从容器可见挂载列表中移除，并注入 OCI `CreateContainer` hook 以组装 `userxattr` OverlayFS 根文件系统 |
| `overlay.nri.scclabs.dev/reset.<c>` | 否 | `"true"` | 挂载前原子清空 `upper/` 和 `work/`，并固定新的基础镜像/digest（递增 `rebaseCount`） |
| `overlay.nri.scclabs.dev/reset-generation.<c>` | 否 | `"gen-2"` | 声明式重置令牌（最长 128 字符，不含空白或控制字符）。当 `upper/`、`work/` 非空或已存在 `.meta/base-image.json` 且已保存的 `resetGeneration` 不同时执行一次原子重置（同时清空 `upper/` 与 `work/`）；后续使用相同令牌重启为幂等操作 |
| `overlay.nri.scclabs.dev/on-digest-mismatch.<c>` | 否 | `"fail"` | 当非空 `upper/` 来自不同的基础镜像 digest 时的处理策略：`"fail"`（默认，拒绝启动）、`"reset"`（原子重置并重新固定）或 `"allow"`（保留 `upper/`，更新 `base-image.json` 并输出警告日志） |
| `overlay.nri.scclabs.dev/shm-size-percent.<c>` | 否 | `"50"` | 将 `/dev/shm` tmpfs 重新挂载为容器 cgroup 内存上限的 `1-100%`（向下对齐到 4096 字节页边界）。若未设置内存上限则记录警告并跳过。与 `shm-size.<c>` **互斥** |
| `overlay.nri.scclabs.dev/shm-size.<c>` | 否 | `"1Gi"` | 将 `/dev/shm` tmpfs 重新挂载为显式 Kubernetes 字节大小（支持 `Ki`/`Mi`/`Gi`/`Ti`/`Pi`、`K`/`k`/`M`/`G`/`T`/`P` 或纯字节数；最小 `4096`，向下对齐到 4096 字节页边界）。与 `shm-size-percent.<c>` **互斥** |
| `overlay.nri.scclabs.dev/ephemeral-paths.<c>` | 否 | `"/tmp,/var/cache"` | 逗号分隔的容器路径列表（最多 32 个，规范绝对路径、非保留路径且 `!= mount.<c>`），挂载全新 `tmpfs`（`rw,nosuid,nodev,relatime`）以避免临时写入落盘到 `upper/`；其下原有的嵌套子挂载（含 `ep == "/run"` 时的 `/var/run/...`）会自动重排到 `tmpfs` 之后挂载 |
| `overlay.nri.scclabs.dev/lower-mounts.<c>` | 否 | `"/opt/toolchain,/opt/models"` | 逗号分隔的容器挂载路径列表（最多 16 个，规范绝对路径、非保留路径、`!= mount.<c>`、彼此互异且不与 `ephemeral-paths.<c>` 重叠），从挂载表移除并作为只读 OverlayFS 下层叠加（`lower0:lower1:...:base`）；允许使用 `ro` 卷挂载 |
| `overlay.nri.scclabs.dev/subdir.<c>` | 否 | `"containers/workspace"` | 相对路径（最长 256 字符，禁止前导 `/`、`.` 或 `..` 分段、控制字符、`,`、`\` 和 `:`），将 `upper/`、`work/` 和 `.meta/` 隔离在 `<rootdisk>/<subdir>/` 下，支持多容器共享同一个 PVC |
| `overlay.nri.scclabs.dev/volatile.<c>` | 否 | `"true"` | 启用 Linux OverlayFS `volatile` 挂载选项，跳过 `syncfs` 同步屏障以提升写入吞吐；首次挂载即永久标记 `work/incompat/volatile/dirty`，重新挂载前必须重置（详见[重挂载与异常关机注意事项](#volatilec-重挂载与异常关机注意事项)） |
| `overlay.nri.scclabs.dev/base-image.<c>` | 否 | `"ubuntu:24.04"` | 可选的基础镜像名称回退值（仅在运行时 NRI / CRI 元数据未提供镜像名时生效，例如 containerd `< 2.1`） |
| `overlay.nri.scclabs.dev/base-digest.<c>` | 否 | `"sha256:..."` | 可选的不可变基础镜像 digest（格式 `<algo>:<hex>`）：运行时未提供镜像 digest 时作为回退值；运行时已提供镜像 digest 时作为一致性断言（两者不一致将 fail-closed 拒绝启动） |

## 重要规则与注意事项

### `/dev/shm` 大小配置互斥规则（`shm-size.<c>` 与 `shm-size-percent.<c>`）

`overlay.nri.scclabs.dev/shm-size.<c>` 与 `overlay.nri.scclabs.dev/shm-size-percent.<c>` **互斥**。若同一容器同时将两者设为非空值，NRI `CreateContainer` 会拒绝创建容器。

- 当需要固定的 `/dev/shm` 大小（例如 `"512Mi"` 或 `"2Gi"`），不随 cgroup 内存上限变化，或容器未设置内存上限时，使用 `shm-size.<c>`。
- 当希望 `/dev/shm` 按 `resources.limits.memory` 的 `1-100%` 动态缩放时，使用 `shm-size-percent.<c>`。如果未配置 `resources.limits.memory`，`overlay-nri` 会输出警告日志并保持 kubelet 默认的 `/dev/shm` 大小不变。

### `volatile.<c>` 重挂载与异常关机注意事项

设置 `overlay.nri.scclabs.dev/volatile.<c>: "true"` 会向 Linux OverlayFS 传入 `volatile` 挂载选项，关闭上层文件系统的同步屏障（`syncfs`）以换取更高的元数据与写入性能。

> **警告**：Linux 内核在首次以 `-o volatile` 挂载 OverlayFS 时即会在 `work/incompat/volatile/dirty` 创建永久脏标记，**即使容器正常退出并干净卸载也不会移除该标记**。因此，同一 `work/` 在未重置前无法再次挂载（内核会直接返回 `EINVAL`），必须在重新挂载前递增 `overlay.nri.scclabs.dev/reset-generation.<c>` 或设置 `overlay.nri.scclabs.dev/reset.<c>: "true"` 以重建 `upper/` 和 `work/`（即使 `upper/` 为空，推进 `reset-generation.<c>` 也会清理 `work/`）。同时，由于关闭了同步屏障，节点崩溃或断电后也不保证落盘一致性；请仅在单次运行或每次重启均伴随重置的场景中启用 `volatile`。

### Fail-Open 防护（`OVERLAY_NRI_ACTIVE=1`）

默认情况下（`--inject-status-env=true` / Helm `injectStatusEnv: true`），`overlay-nri` 会向每个由其处理的容器注入环境变量 `OVERLAY_NRI_ACTIVE=1`。

如果 containerd 配置为在 NRI 插件失败时 fail-open，或 Pod 启动时节点上缺少 `overlay-nri` DaemonSet，容器将会以原始 PVC 挂载在 `mount.<c>` 的方式启动，而非持久化的 `/` OverlayFS。容器入口脚本可以检查该环境变量，防止静默回退到非持久化根文件系统：

```sh
if [ "${OVERLAY_NRI_ACTIVE:-}" != "1" ]; then
  echo "FATAL: overlay-nri did not inject persistent rootfs (OVERLAY_NRI_ACTIVE!=1)" >&2
  exit 1
fi
```

## 示例

### 持久化工作区（声明式重置与临时目录）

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

### 共享 PVC（`subdir.<c>`）与只读工具层（`lower-mounts.<c>`）

两个容器在各自隔离的子目录下共享同一个 RWO PVC，同时 `worker` 容器将一个只读工具链 PVC 叠加到根文件系统的 `lowerdir` 中：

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

### 非特权用户命名空间 Pod（`hostUsers: false`，Linux `>= 6.3`）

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
