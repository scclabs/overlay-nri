# overlay-nri

`overlay-nri` 是一个无状态的 containerd / CRI-O NRI 插件，用于在非特权模式下为容器提供持久化的 OverlayFS 根文件系统。默认零网络端口、零 Kubernetes API RBAC。

任何挂载了 RWO 块存储 PVC（如 Ceph RBD 或 VAST Block）的 Pod，只需通过 Pod 注解即可启用全根文件系统持久化，无需为容器授予 `CAP_SYS_ADMIN`、`CAP_MKNOD` 或 `SeccompProfile: Unconfined`。

## 核心特性

- **非特权持久化**：在 OCI `CreateContainer` hook 中组装 `userxattr` OverlayFS 根文件系统，支持 `containerd`、`CRI-O` 及 Kubernetes User Namespaces（`hostUsers: false`）。
- **默认零端口、零 RBAC**：仅连接本地 NRI Unix Socket，以最小权限运行；Prometheus `/metrics`、`Service` 和 `ServiceMonitor` 默认关闭。
- **低延迟与安全护栏**：NRI 阶段零磁盘 I/O，支持 `OVERLAY_NRI_ACTIVE=1` Fail-Open 防护、命名空间/路径前缀策略校验，以及 `--preflight` / `--inspect` 诊断命令。
- **灵活的生命周期与挂载控制**：支持声明式重置、多容器共享 PVC（`subdir`）、只读多层叠加（`lower-mounts`）、临时目录（`ephemeral-paths`）、`/dev/shm` 大小控制与可配置注解前缀。

详细设计与实现见下方文档。

## 快速开始

### 1. 安装 DaemonSet

```bash
helm upgrade --install overlay-nri oci://ghcr.io/scclabs/charts/overlay-nri \
  --namespace kube-system
```

### 2. 在 Pod 容器中启用

在容器中挂载 RWO PVC（例如 `/mnt/.overlay-rootdisk`），并为目标容器 `<c>` 添加 Pod 注解（完整注解说明见 [docs/usage.md](docs/usage.md)）：

```yaml
metadata:
  annotations:
    overlay.nri.scclabs.dev/mount.workspace: /mnt/.overlay-rootdisk
    overlay.nri.scclabs.dev/shm-size.workspace: "1Gi"
    overlay.nri.scclabs.dev/ephemeral-paths.workspace: "/tmp,/var/cache"
```

## 文档

| 文档 | 内容 |
|---|---|
| [docs/architecture.md](docs/architecture.md) | 两阶段 NRI + OCI hook 生命周期、多层 `lowerdir`、`subdir` 布局、崩溃安全重置、用户命名空间与 CRI-O 兼容性 |
| [docs/deployment.md](docs/deployment.md) | 前置条件、Helm 安装、`values.yaml` 参数参考、守护进程 CLI 参数、健康探针、`--preflight`/`--inspect` 诊断与安全模型 |
| [docs/usage.md](docs/usage.md) | 完整 Pod 注解参考、互斥规则、`volatile` 注意事项、`OVERLAY_NRI_ACTIVE=1` Fail-Open 防护与配置示例 |
| [docs/development.md](docs/development.md) | 本地 `make` 命令、CI 检查与发布流程 |

## 许可证

Apache License 2.0
