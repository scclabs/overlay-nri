# Build static overlay-nri binary (serves both daemon and --oci-hook modes)
ARG BASE_IMAGE=golang:1.26
FROM --platform=$BUILDPLATFORM ${BASE_IMAGE} AS builder
ARG TARGETOS=linux
ARG TARGETARCH=amd64
ARG VERSION=dev

WORKDIR /workspace
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
	go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o overlay-nri ./cmd/overlay-nri

FROM gcr.io/distroless/static:nonroot
USER 0:0
COPY --from=builder /workspace/overlay-nri /overlay-nri
ENTRYPOINT ["/overlay-nri"]
