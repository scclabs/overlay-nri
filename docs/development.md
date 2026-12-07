# Development, Testing & Release

## Local Commands

```bash
make vet         # Run go vet on host and GOOS=linux GOARCH=amd64
make lint        # Run vet plus golangci-lint on host and GOOS=linux GOARCH=amd64
make test        # Run unit tests with -race (Linux hosts also run kernel tests under root)
make build       # Build static Linux binary -> bin/overlay-nri
make helm-lint   # Run helm lint and helm template on charts/overlay-nri
make docker-build IMG=<registry>/overlay-nri:dev
```

## CI & Release

- **CI** ([.github/workflows/ci.yml](../.github/workflows/ci.yml)): runs `make vet`, `sudo $(which go) test -v -race ./...`, `make build`, and `make helm-lint` on PRs and pushes to `main`.
- **Release** ([.github/workflows/release.yml](../.github/workflows/release.yml)): triggered on `v*` tags; builds multi-arch images (`linux/amd64`, `linux/arm64`) tagged without the leading `v` (e.g. `0.2.0`) to `ghcr.io/scclabs/overlay-nri` and packages/pushes the Helm chart with matching `--version` and `--app-version` to `oci://ghcr.io/scclabs/charts`.
