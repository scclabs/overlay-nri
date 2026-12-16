# 部署与配置

## 前置条件

- Kubernetes 节点运行启用了 NRI 的 `containerd`（`[plugins."io.containerd.nri.v1.nri"] disable = false`）或 `CRI-O`。
- Linux 内核 `>= 5.11`，支持非特权 `userxattr` OverlayFS 和 `openat2`（`RESOLVE_BENEATH` / `RESOLVE_NO_SYMLINKS` / `RESOLVE_IN_ROOT`），且底层 PVC 文件系统支持 `d_type`（`ftype=1`）和 `user.*` 扩展属性。
- 若需使用 Kubernetes 用户命名空间（`hostUsers: false`），Linux 内核需 `>= 6.3`。

## Helm 安装

### 默认零端口安装

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --namespace kube-system
```

### 启用 Prometheus 指标与策略护栏

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --namespace kube-system \
  --set metrics.enabled=true \
  --set metrics.serviceMonitor.enabled=true \
  --set policy.allowedRootdiskPrefixes[0]=/var/lib/kubelet/pods/ \
  --set policy.excludedNamespaces[0]=kube-system
```

## Values 参数参考

完整默认值定义在 [charts/overlay-nri/values.yaml](../charts/overlay-nri/values.yaml)。

| 参数 | 默认值 | 说明 |
|---|---|---|
| `image.repository` | `ghcr.io/scclabs/overlay-nri` | 容器镜像仓库 |
| `image.tag` | `""` | 镜像标签覆盖（默认使用 `.Chart.AppVersion`） |
| `image.digest` | `""` | 可选的不可变镜像摘要（`sha256:...`）；设置后渲染为 `<repository>@<digest>` |
| `image.pullPolicy` | `IfNotPresent` | 镜像拉取策略 |
| `imagePullSecrets` | `[]` | 私有镜像仓库拉取密钥 |
| `nriSocketPath` | `/var/run/nri/nri.sock` | 宿主机上 containerd 或 CRI-O 暴露 NRI Unix Socket 的路径 |
| `hookInstallPath` | `/opt/overlay-nri/bin/overlay-nri` | 宿主机上原子安装 OCI hook 静态二进制文件的路径 |
| `pluginName` | `overlay-nri` | 向容器运行时注册的 NRI 插件名称 |
| `pluginIdx` | `"10"` | 两位数字的 NRI 插件索引 |
| `annotationPrefix` | `"overlay.nri.scclabs.dev/"` | Pod 注解键前缀（`--annotation-prefix`）；必须是以 `/` 结尾的 DNS 子域名 |
| `hookTimeout` | `"30s"` | 注入的 OCI `CreateContainer` hook 超时时间（`--hook-timeout`，向上取整为整秒，最大 `1h`）；重置垃圾清理预算上限为其一半 |
| `injectStatusEnv` | `true` | 向由 `overlay-nri` 处理的容器注入 `OVERLAY_NRI_ACTIVE=1` |
| `logging.level` | `"info"` | 守护进程日志级别（`debug`、`info`、`warn`、`error`） |
| `logging.format` | `"text"` | 守护进程结构化日志格式（`text` 或 `json`） |
| `policy.allowedRootdiskPrefixes` | `[]` | 允许作为 rootdisk 和 `lower-mounts` 源路径的宿主机路径前缀列表（位于 `policy.kubeletDir` 下的路径仍始终强制执行按 Pod UID 的卷目录隔离） |
| `policy.allowedNamespaces` | `[]` | 允许启用插件的 Pod 命名空间白名单（为空时允许所有未被排除的命名空间） |
| `policy.excludedNamespaces` | `[]` | 禁止启用插件的 Pod 命名空间黑名单（优先级高于 `allowedNamespaces`） |
| `policy.kubeletDir` | `/var/lib/kubelet` | 宿主机 kubelet 根目录；所有位于该目录下（或 `allowedRootdiskPrefixes` 为空时）的卷源均被严格限制在 `<kubeletDir>/pods/<podUID>/volumes/` 下，并拒绝只读投影卷及未显式放行的 `emptyDir` |
| `policy.allowEmptyDir` | `false` | 是否允许使用 Kubernetes `emptyDir` 卷、宿主机根分区或非挂载点目录作为 rootdisk（仅建议用于测试） |
| `admissionPolicy.enabled` | `false` | 创建 `ValidatingAdmissionPolicy` 与 `ValidatingAdmissionPolicyBinding`，禁止非豁免调用方新增、修改或删除 `<annotationPrefix>*` Pod 注解，同时放行未改动这些注解的常规 Pod `UPDATE`（如 Kueue、VPA、kubelet、CNI 等控制器） |
| `admissionPolicy.exemptGroups` | `["system:masters"]` | 允许管理 `<annotationPrefix>*` Pod 注解的豁免用户组列表（显式设为 `[]` 时保留空列表，不会回退到默认值） |
| `admissionPolicy.exemptServiceAccounts` | `[]` | 允许管理 `<annotationPrefix>*` Pod 注解的豁免用户名列表；ServiceAccount 须填写完整的 `system:serviceaccount:<namespace>:<name>` 用户名 |
| `metrics.enabled` | `false` | 启用 `/metrics` HTTP 监听、容器 `metrics` 端口及 ClusterIP `Service` |
| `metrics.bindAddress` | `"0.0.0.0"` | 启用 `metrics.enabled=true` 时 `--metrics-addr` 的绑定地址 |
| `metrics.port` | `9090` | `--metrics-addr`、容器 `metrics` 端口和 `Service` 使用的端口 |
| `metrics.serviceMonitor.enabled` | `false` | 创建 `monitoring.coreos.com/v1` `ServiceMonitor`（需先启用 `metrics.enabled=true`） |
| `metrics.serviceMonitor.interval` | `"30s"` | `ServiceMonitor` 的 Prometheus 抓取间隔 |
| `metrics.serviceMonitor.labels` | `{}` | `ServiceMonitor` 的额外元数据标签（例如 `release: prometheus`） |
| `serviceAccount.create` | `false` | 是否创建 `ServiceAccount`（`automountServiceAccountToken: false`） |
| `serviceAccount.name` | `""` | 显式指定要使用或创建的 `ServiceAccount` 名称 |
| `serviceAccount.annotations` | `{}` | 创建的 `ServiceAccount` 上的注解 |
| `updateStrategy` | `RollingUpdate (maxUnavailable: 1)` | DaemonSet 的 `spec.updateStrategy` |
| `priorityClassName` | `system-node-critical` | DaemonSet 使用的 PriorityClass |
| `podAnnotations` | `{}` | DaemonSet Pod 的额外注解 |
| `podLabels` | `{}` | DaemonSet Pod 的额外标签 |
| `nodeSelector` | `{}` | 节点选择器约束 |
| `tolerations` | `[{"operator": "Exists"}]` | DaemonSet 容忍度配置 |
| `affinity` | `{}` | Pod 亲和性 / 反亲和性规则 |
| `resources` | 请求 `10m`/`16Mi`，上限 `100m`/`64Mi` | 容器资源请求与限制 |
| `extraArgs` | `[]` | 追加到 DaemonSet 容器 `args` 的额外 CLI 参数 |
| `extraEnv` | `[]` | DaemonSet 容器的额外环境变量 |

## 守护进程 CLI 参数

直接以守护进程模式运行 `overlay-nri` 二进制文件时支持以下参数：

| 参数 | 说明 |
|---|---|
| `--socket-path` | containerd / CRI-O NRI Unix Socket 路径（默认 `/var/run/nri/nri.sock`） |
| `--hook-path` | 宿主机上安装 OCI hook 静态二进制文件的路径（默认 `/opt/overlay-nri/bin/overlay-nri`） |
| `--ready-file` | 与 NRI 保持连接时写入的本地就绪文件路径（默认 `/tmp/overlay-nri.ready`） |
| `--live-file` | 守护进程在整个生命周期内持有独占 `flock` 的本地文件路径（默认 `/tmp/overlay-nri.live`；必须与 `--ready-file` 不同） |
| `--plugin-name` | NRI 插件名称（默认 `overlay-nri`） |
| `--plugin-idx` | 两位数字的 NRI 插件索引（默认 `10`） |
| `--annotation-prefix` | Pod 注解键前缀（默认 `overlay.nri.scclabs.dev/`） |
| `--hook-timeout` | 注入的 OCI `CreateContainer` hook 超时时间，向上取整为整秒（默认 `30s`，`0` 表示不限时，最大 `1h`） |
| `--inject-status-env` | 向由 `overlay-nri` 处理的容器注入 `OVERLAY_NRI_ACTIVE=1`（默认 `true`） |
| `--log-level` | 结构化日志级别（`debug`、`info`、`warn`、`error`；默认 `info`） |
| `--log-format` | 结构化日志及 `--preflight` 的输出格式（`text` 或 `json`；默认 `text`） |
| `--allowed-rootdisk-prefixes` | 逗号分隔的宿主机路径前缀列表，允许用于 rootdisk 和 `lower-mounts` 源路径（按目录边界匹配；位于 `--kubelet-dir` 下的路径仍会强制校验当前 Pod UID） |
| `--allowed-namespaces` | 逗号分隔的命名空间白名单，仅允许列表中的命名空间启用插件 |
| `--excluded-namespaces` | 逗号分隔的命名空间黑名单，拒绝列表中的命名空间启用插件 |
| `--kubelet-dir` | 宿主机 kubelet 根目录（默认 `/var/lib/kubelet`），用于将卷源路径限制在 `<kubelet-dir>/pods/<podUID>/volumes/` 下，并拒绝 `secret`/`configmap`/`projected`/`downward-api` 只读卷及默认禁用的 `emptyDir` |
| `--allow-emptydir` | 允许使用 Kubernetes `emptyDir` 卷、宿主机根分区或非挂载点目录作为 rootdisk（默认 `false`，仅用于测试） |
| `--metrics-addr` | Prometheus `/metrics`、`/healthz` 和 `/readyz` 的 HTTP 监听地址（为空时禁用；例如 `0.0.0.0:9090`） |
| `--version` | 打印二进制版本并退出 |

启用 `--metrics-addr` 后，`/metrics` 会暴露 `overlay_nri_build_info`、`overlay_nri_connected`、`overlay_nri_reconnects_total`、`overlay_nri_create_container_total` 和 `overlay_nri_create_container_duration_seconds`，同时 `/healthz` 和 `/readyz` 会暴露 HTTP 存活与就绪状态（失败时返回 `503`）。该监听器采用极简的内置有界 HTTP/1.1 响应器（二进制不链接 `net/http`）：仅支持 `GET`/`HEAD`、最多 16 个并发连接、5 秒超时、4 KiB 请求头上限，且每个连接仅处理单个请求。

OCI hook 模式还支持 `--cleanup-budget`（默认 `5s`），用于限制容器启动前清理重置垃圾目录的最长时间；NRI 插件会自动将其限制为不超过 `--hook-timeout` 的一半。

## 健康探针：`--liveness` 与 `--health-check`

DaemonSet 将存活探针与就绪探针分离，避免 containerd/CRI-O 短暂重启导致 kubelet 误杀并重启 DaemonSet Pod：

- **存活探针（`--liveness --live-file=<path> --hook-path=<path>`）**：通过非阻塞共享锁探测守护进程在 `--live-file` 上持有的独占 `flock`（守护进程退出、被 `SIGKILL` 或 OOM 时内核会立即释放锁，无需定时器或磁盘写入），并校验 `--hook-path` 处已安装的 OCI hook 二进制文件是否存在且有效。对应 `livenessProbe`（`initialDelaySeconds: 5`，`periodSeconds: 15`，`timeoutSeconds: 2`，`failureThreshold: 3`）。
- **就绪探针（`--health-check --socket-path=<sock> --hook-path=<path>`）**：校验 NRI 就绪文件（`--ready-file`，必须为普通文件而非符号链接）、`--socket-path` 是否为有效的 Unix Socket，以及 `--hook-path` 是否有效。对应 `readinessProbe`（`initialDelaySeconds: 2`，`periodSeconds: 10`，`timeoutSeconds: 2`，`failureThreshold: 3`）。

## 诊断命令

同一 `overlay-nri` 二进制文件内置了独立的诊断子命令，用于节点环境检查与 rootdisk 只读巡检：

### 节点预检（`--preflight`）

检查宿主机内核与运行时前置条件，默认输出人类可读的状态行（传入 `--log-format=json` 时输出包含 `ok`、`kernel` 和 `checks` 字段的 JSON 报告）：

```bash
overlay-nri --preflight \
  --socket-path=/var/run/nri/nri.sock \
  --hook-path=/opt/overlay-nri/bin/overlay-nri \
  --log-format=json
```

检查项包括：`openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` 支持、内核版本（`userxattr` 需 `>= 5.11`，同时标注 `hostUsers: false` 需 `>= 6.3`）、`/proc/filesystems` 中的 `overlay`、`userxattr` OverlayFS 挂载探测（缺少 `CAP_SYS_ADMIN` 时优雅跳过）、NRI Socket 存在性以及 hook 二进制路径与可写性。

### Rootdisk 只读检查（`--inspect`）

通过 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)` 严格以只读方式检查现有 rootdisk（或隔离的 `subdir`），输出 JSON 摘要，包含 `.meta/base-image.json`、`upper/` 与 `work/` 存在状态、文件/目录/whiteout 数量、字节占用、`user.overlay.*` xattr 数量以及待清理的 `.reset-trash-*` 目录数（`resetTrash`）。缺失的 `subdir` 仅会报告，绝不会自动创建：

```bash
overlay-nri --inspect --rootdisk=/var/lib/kubelet/pods/<uid>/volumes/kubernetes.io~csi/<pv>/mount
overlay-nri --inspect --rootdisk=/mnt/shared-pvc --subdir=containers/workspace
```

## 安全模型

- **默认零网络端口、零 RBAC**：在默认配置下（`metrics.enabled: false`、`serviceAccount.create: false`），Helm chart 不暴露任何容器端口，不创建 `Service`/`ServiceMonitor`/`ServiceAccount` 对象，并强制设置 `automountServiceAccountToken: false` 和 `enableServiceLinks: false`。即使手动启用 `metrics.enabled: true`，也不会申请任何 Kubernetes API 权限，且仍保持 `automountServiceAccountToken: false`。
- **最小权限 DaemonSet 容器**：以 `allowPrivilegeEscalation: false`、`readOnlyRootFilesystem: true`、`seccompProfile: RuntimeDefault`、`/tmp` 挂载 `emptyDir.sizeLimit: 1Mi` 以及 `capabilities: drop ALL, add DAC_OVERRIDE` 运行（`DAC_OVERRIDE` 仅用于连接 containerd 的 `0700` NRI Socket 并将静态 hook 二进制原子安装到 `/opt/overlay-nri/bin`）。守护进程创建或探测的所有文件（hook 二进制、就绪文件与存活文件）均相对于目录描述符使用 `O_NOFOLLOW` 打开，拒绝植入的符号链接。
- **加固的 OCI hook 与按 Pod 卷隔离**：NRI 阶段对所有位于 `--kubelet-dir` 下的源路径强制要求非空 Pod UID 并校验 `<kubelet-dir>/pods/<podUID>/volumes/` 边界（拒绝跨 Pod 卷引用、`secret`/`configmap`/`projected`/`downward-api` 只读卷以及未开启 `--allow-emptydir` 时的 `emptyDir`）。OCI hook 在 `runc` 应用 `RuntimeDefault` Seccomp 之前运行，对 rootdisk 顶层路径采用末级 `O_NOFOLLOW` 打开（兼容将 `/var` 或 `/var/lib/kubelet` 配置为管理员符号链接的节点，同时通过 `statx(STATX_ATTR_MOUNT_ROOT)` 拒绝任意分区上的非挂载点普通子目录），对 rootdisk 内部元数据、子目录和 `/dev/shm` 调整大小使用 `openat2(RESOLVE_BENEATH | RESOLVE_NO_SYMLINKS)`（配合 `flock` 锁），对子挂载迁移使用 `openat2(RESOLVE_IN_ROOT | RESOLVE_NO_MAGICLINKS)`。
