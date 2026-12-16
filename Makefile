IMG ?= ghcr.io/scclabs/overlay-nri:latest
GOARCH ?= amd64
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)

.PHONY: test e2e e2e-docker e2e-k8s vet lint build docker-build docker-push helm-lint

test:
	go test -race ./...

e2e:
	go test -v -race -count=1 ./test/e2e

e2e-docker:
	docker run --rm --privileged -v "$(CURDIR):/src" -v "$$(go env GOMODCACHE):/go/pkg/mod" -w /src golang:1.26 go test -v -race -count=1 ./test/e2e

e2e-k8s:
	OVERLAY_NRI_K8S_E2E=1 go test -v -count=1 -timeout 15m ./test/e2e -run TestK8sE2E

vet:
	go vet ./...
	GOOS=linux GOARCH=$(GOARCH) go vet ./...

lint: vet
	@if command -v golangci-lint >/dev/null 2>&1; then \
		golangci-lint run ./... && GOOS=linux GOARCH=$(GOARCH) golangci-lint run ./...; \
	fi

build:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) \
		go build -trimpath -ldflags="-s -w -X main.version=$(VERSION)" -o bin/overlay-nri ./cmd/overlay-nri

docker-build:
	docker build --platform linux/$(GOARCH) --build-arg TARGETARCH=$(GOARCH) --build-arg VERSION=$(VERSION) -t $(IMG) .

docker-push:
	docker push $(IMG)

helm-lint:
	helm lint charts/overlay-nri
	helm template overlay-nri charts/overlay-nri >/dev/null
