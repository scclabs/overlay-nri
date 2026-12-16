# 开发、测试与发布

## 本地命令

```bash
make vet         # 在当前主机与 GOOS=linux GOARCH=amd64 下运行 go vet
make lint        # 在当前主机与 GOOS=linux GOARCH=amd64 下运行 vet 与 golangci-lint
make test        # 使用 -race 运行全部单元测试与进程级/内核 E2E 测试（Linux 宿主机在 root 权限下还会运行完整两阶段内核 OverlayFS E2E 测试）
make e2e         # 使用 -race -count=1 运行 test/e2e 套件
make e2e-docker  # 在特权 Linux 容器中运行完整的两阶段 NRI + OCI hook + OverlayFS 内核 E2E 套件
make e2e-k8s     # 针对当前 kubectl 集群运行 Kubernetes E2E 测试（需要 OVERLAY_NRI_K8S_E2E=1）
make build       # 构建静态 Linux 二进制 -> bin/overlay-nri
make helm-lint   # 对 charts/overlay-nri 运行 helm lint 与 helm template
make docker-build IMG=<registry>/overlay-nri:dev
```

## CI 与发布

- **CI**（[.github/workflows/ci.yml](../.github/workflows/ci.yml)）：在 PR 和推送至 `main` 时运行 `make vet`、`sudo $(which go) test -v -race ./...`、`make build` 和 `make helm-lint`。
- **Release**（[.github/workflows/release.yml](../.github/workflows/release.yml)）：在推送 `v*` 标签时触发；首先在 `verify` 任务中通过 `go vet ./...`、`go test -race ./...` 和 `helm lint charts/overlay-nri`，随后构建多架构镜像（`linux/amd64`、`linux/arm64`），去掉前导 `v` 作为标签推送至 `ghcr.io/scclabs/overlay-nri`，并使用匹配的 `--version` 与 `--app-version` 打包推送 Helm chart 至 `oci://ghcr.io/scclabs/charts`。
