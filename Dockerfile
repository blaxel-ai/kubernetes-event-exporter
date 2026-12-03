# syntax=docker/dockerfile:1.7
# The build stage runs on the build machine's own platform and cross-compiles
# for the target: compiling under emulation (arm64 on an amd64 runner, or
# amd64 on an Apple Silicon Mac) is many times slower, and can crash Go.
FROM --platform=$BUILDPLATFORM golang:1.27.3 AS builder

ENV PKG github.com/blaxel-ai/kubernetes-event-exporter/pkg

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG VERSION
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags="-s -w -X ${PKG}/version.Version=${VERSION}" -o /main .

FROM gcr.io/distroless/static:nonroot
COPY --from=builder --chown=nonroot:nonroot /main /kubernetes-event-exporter

# https://github.com/GoogleContainerTools/distroless/blob/main/base/base.bzl#L8C1-L9C1
USER 65532

ENTRYPOINT ["/kubernetes-event-exporter"]
