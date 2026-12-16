# 架构与生命周期

`overlay-nri` 是一个无状态的 Kubernetes containerd / CRI-O NRI 插件。它利用挂载到容器中的 RWO 块存储 PVC（如 Ceph RBD 或 VAST Block），组装持久化的 `userxattr` OverlayFS 容器根文件系统，而无需授予工作负载容器 `CAP_SYS_ADMIN`、`CAP_MKNOD` 或 `SeccompProfile: Unconfined`。

## 两阶段执行模型

1. **NRI 插件桩（`--socket-path=/var/run/nri/nri.sock`）**：
   - 订阅 `CreateContainer`、`StopContainer`、`RemoveContainer` 和 `RemovePodSandbox` 事件，并在连接或重连时通过 `Synchronize` 从存活非停止容器重建每个 Pod 的 `(rootdisk, subdir)` 占用表（阻止同一 Pod 内并发共享同一 overlay 目标，同时支持 `initContainer` 退出后主容器顺序复用以及 DaemonSet 重启后的状态恢复）。
   - 执行零磁盘 I/O（并对未启用插件的 Pod 保持零堆内存分配的快速路径），确保耗时远低于 containerd 的 2 秒 `plugin_request_timeout`。
   - 识别 `--annotation-prefix`（默认为 `overlay.nri.scclabs.dev/`）前缀下的注解。
   - 对已启用的容器执行集群策略与按 Pod 卷路径隔离校验（启动时一次性编译 `--allowed-namespaces`、`--excluded-namespaces`、`--allowed-rootdisk-prefixes`，并对 `--kubelet-dir` 下的路径始终强制校验 `<kubelet-dir>/pods/<podUID>/volumes/`），所有校验全部通过后才记录容器对 rootdisk 的占用。
   - 从容器可见的挂载列表中移除原始的 `mount.<c>` rootdisk 挂载和所有 `lower-mounts.<c>` 挂载；为 `ephemeral-paths.<c>` 添加全新 `tmpfs` 挂载（跳过容器 spec 中已存在的挂载路径，并将位于该路径之下或 `ep == "/run"` 时位于 `/var/run/...` 之下的保留子挂载按原顺序重排到 `tmpfs` 之后，避免覆盖遮蔽）；注入 `OVERLAY_NRI_ACTIVE=1`（当 `--inject-status-env=true` 时）；并注入指向宿主机静态二进制（`--hook-path=/opt/overlay-nri/bin/overlay-nri`）的 OCI `CreateContainer` hook（使用固定最小 `PATH` 环境变量，且 `--hook-timeout` 向上取整为整秒；hook 的 `--cleanup-budget` 上限为该超时时间的一半）。
2. **OCI `CreateContainer` Hook（`--oci-hook`）**：
   - 由 `runc`（或兼容的 OCI 运行时）在容器的 mount namespace 中、紧邻 `pivot_root` 和 `RuntimeDefault` Seccomp 配置之前调用。
   - 解析 bundle 中的 `config.json`，读取 `root.path` 以及 `linux.uidMappings` / `linux.gidMappings`（用于检测 `hostUsers: false` 用户命名空间）。
   - 在独占 `flock` 锁保护下校验/固定或原子重置 `.meta/base-image.json`（遵循 `reset.<c>`、`reset-generation.<c>` 和 `on-digest-mismatch.<c>`）。
   - 按需使用 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS | RESOLVE_NO_MAGICLINKS)` 调整 `/dev/shm` tmpfs 大小（`--shm-bytes`）。
   - 组装只读 `lowerdir` 层栈（可选的 `--lower-dir` 叠加层 + 原始容器基础镜像 rootfs），挂载 `userxattr` OverlayFS（可选 `volatile`），通过 `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)` 和 `MS_MOVE` 将直接子挂载（GPU 驱动挂载、Pod 卷、`ephemeral-paths` tmpfs）迁移到 `merged`，最后将 `merged` 挂载到 `rootfs`。

## Rootdisk 磁盘布局与 `subdir` 隔离

当未设置 `overlay.nri.scclabs.dev/subdir.<c>` 时，overlay 状态直接保存在 `<rootdisk>/` 下；当设置了 `subdir.<c>`（例如 `containers/workspace`）时，状态隔离在 `<rootdisk>/<subdir>/` 下：

```text
<rootdisk>/
└── [<subdir>/]
    ├── upper/                  # 持久化可写 OverlayFS upperdir（0755，归属映射后的 root）
    ├── work/                   # OverlayFS workdir（0700）
    └── .meta/                  # 元数据与锁目录（0700）
        └── base-image.json     # 0600：记录固定的 imageRef、imageDigest、resetGeneration、createdAt、rebaseCount、xattrNamespace ("user")
```

为防止来自不可信 PVC rootdisk 内部的符号链接逃逸，`subdir.<c>` 的每一段路径都会经过严格校验（规范相对路径，最长 256 字符，禁止 `.`/`..`、控制字符、`,`、`\` 和 `:`），并使用 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` 逐级遍历和创建。

## 多层 `lowerdir` 组装

当指定了 `overlay.nri.scclabs.dev/lower-mounts.<c>` 时，NRI 插件会提取每个匹配卷挂载的宿主机源路径（允许只读 `ro` 挂载），将其从容器可见挂载列表中移除，并按顺序以可重复的 `--lower-dir=<host-path>` 参数传递给 OCI hook。

在 hook 的私有 `tmpfs` 暂存目录（`.overlay-nri-stage`）中：

1. 将原始容器镜像 rootfs 以非递归方式 bind mount 并重新挂载为只读至 `<stage>/lower`（不包含 `/proc`、`/dev`、`/sys`、`/etc/hosts` 及其他子挂载）。
2. 在**执行任何重置之前**，逐个校验每个 `--lower-dir`，以 `O_PATH` 打开，并通过设备号/inode 检查确保它与所有其他下层目录以及 rootdisk 目标互不相同，随后 bind mount 并重新挂载为只读（`MS_BIND|MS_REMOUNT|MS_RDONLY`）至 `<stage>/lower-extra-<i>`。
3. 按以下选项挂载 OverlayFS：

   ```text
   lowerdir=<extra0>:<extra1>:...:<base>,upperdir=<target>/upper,workdir=<target>/work,metacopy=off,index=off,redirect_dir=nofollow,userxattr[,volatile]
   ```

   路径中的 `\`、`,` 和 `:` 会被转义。由于 OverlayFS 从左到右搜索 `lowerdir`，优先级为 `extra0` > `extra1` > ... > 基础镜像 `<base>`，而所有运行时写入均由 `upper/` 承接，不会修改任何只读下层。

## `reset-generation`、Digest 不匹配与崩溃安全的先重命名原子重置

### 触发重置与 Digest 策略

在 `.meta/` 的独占 `flock` 锁保护下，`PrepareRootDisk` 按以下逻辑判定：

1. **显式或声明式重置**：如果 `reset.<c>: "true"`，或者 `reset-generation.<c>` 非空、目标已初始化（`upper/` 非空、`work/` 非空或 `.meta/base-image.json` 已存在）且其中的 `resetGeneration` 与当前值不同，则执行重置。重置完成后，`.meta/base-image.json` 会记录新的 `resetGeneration`，后续使用相同令牌的重启均为幂等空操作。
2. **Digest 不匹配（`on-digest-mismatch.<c>`）**：当 `upper/` 非空且解析出的镜像 digest 与 `base-image.json` 中记录的不一致时：
   - `"fail"`（默认）：拒绝启动容器并返回不匹配错误。
   - `"reset"`：执行原子重置，递增 `rebaseCount`，并固定新的 digest 和 `resetGeneration`。
   - `"allow"`：保留 `upper/`，使用新的 digest/ref 更新 `base-image.json` 并递增 `rebaseCount`，同时向 `stderr` 输出警告日志。

### 崩溃安全的先重命名原子重置

为避免原地删除 `upper/` 和 `work/` 时因节点崩溃或断电留下半删除的损坏状态，重置采用先重命名（rename-first）流程：

1. 获取锁后，清理 `.meta/` 中残留的 `.base-image.json.*.tmp` 临时文件。
2. 使用 `renameat` 将现有的 `upper` 和 `work` 目录原子重命名为同一目标目录下的唯一名称 `.reset-trash-<pid>.<seq>.<dir>`。无论 `upper/` 中有多少文件，该操作均为 `O(1)`。
3. 创建全新的 `upper/` 和 `work/` 目录（若存在用户命名空间映射，则执行 UID/GID `fchown`）。
4. 原子写入新的 `.meta/base-image.json`（独占创建临时文件 + `fsync` + `renameat` + 目录 `fsync`）。
5. 清理 `.reset-trash-*`（包括此前因中断或预算耗尽遗留的垃圾目录）：采用迭代式 `getdents64` 遍历引擎，所有路径分量均通过 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` 解析，任意深度下最多保持 32 个打开的目录描述符，并在达到 `--cleanup-budget`（默认 `5s`，上限为 hook 超时时间的一半）时停止。剩余未清理的垃圾目录会由 `--inspect` 报告为 `resetTrash`，并在后续容器启动时继续清理，因此即使 `upper/` 极其庞大，也不会导致容器启动超过 hook 超时时间。

## 用户命名空间（`hostUsers: false`，Linux `>= 6.3`）

对于配置了 `hostUsers: false` 的 Pod，OCI hook 会从 bundle `config.json` 中解析 `linux.uidMappings` 和 `linux.gidMappings`。当容器 UID/GID `0` 映射到非零宿主机 UID/GID 时，hook 会将映射后的宿主机 ID 传递给 `PrepareRootDisk`，由其对新建或重置后的 `upper/` 目录执行 `fchown`，确保用户命名空间内的非特权 root 拥有 OverlayFS 的上层目录。

内核要求：
- `userxattr` OverlayFS 需要 **Linux `>= 5.11`**。
- 在用户命名空间（`hostUsers: false`）中使用 `userxattr` OverlayFS 需要 **Linux `>= 6.3`**。
- 底层 PVC 文件系统必须支持 `d_type`（`ftype=1`）和 `user.*` 扩展属性。元数据中记录 `xattrNamespace: "trusted"`（`userxattr` 之前的旧布局）的 rootdisk 会被拒绝，请清空或重建此类卷。

## 基础镜像解析与 CRI-O 兼容性

基础镜像名称与 digest 按以下优先级顺序解析（运行时提供的真实 CRI 元数据优先，以防不可信 Pod 注解伪造镜像 digest）：

1. NRI `Container.Image` 字段（`Name` / `Digest`）。
2. CRI 容器注解，按顺序检查：
   - `io.kubernetes.cri.image-name`（containerd）
   - `io.kubernetes.cri-o.ImageName`（CRI-O）
   - `io.kubernetes.cri-o.ImageRef`（CRI-O，支持 `repo@sha256:...` 与裸 `sha256:`/`sha512:` digest）
3. Pod 注解 `overlay.nri.scclabs.dev/base-image.<c>` 和 `overlay.nri.scclabs.dev/base-digest.<c>`：仅在运行时未提供对应字段时作为回退（例如 containerd `< 2.1`）。若运行时已提供 `imageDigest` 且同时配置了非空的 `base-digest.<c>`，两者归一化后的 digest 必须一致，否则将 fail-closed 拒绝创建容器。
4. 无论 `imageDigest` 是否已非空，解析出的 `imageRef` 均始终通过 `ExtractImageDigest` 剥离内嵌的 `@<algo>:<hex>` 后缀（若 `imageDigest` 为空则提取该内嵌 digest；若两者均存在但冲突则拒绝启动）。所有解析出的引用和 digest 均会经过严格格式校验。

## 子挂载迁移

hook 仅读取一次 `/proc/self/mountinfo`，并仅选择 `rootfs` 下*可见的*直接子挂载：被同一路径或父路径上的后续挂载遮蔽的挂载（例如后续挂载 `/var` 之下的 `/var/cache`）会被跳过，而嵌套挂载会随其父挂载一起迁移。每个选中的挂载通过 `/proc/self/fd` 使用 `MS_MOVE` 移入 `merged`，私有暂存 `tmpfs` 的大小上限为 `size=64k,nr_inodes=64`。
