# Shared build for every Go service.
#   docker build -f services/Dockerfile.go --build-arg SERVICE=upload-service .
#
# The build context is the repo root so the Go workspace and the shared pkg
# module are both visible.

# ---- build ----
# Must match the `go` directive in services/go.work. The golang images pin
# GOTOOLCHAIN=local, so unlike CI they cannot auto-download a newer toolchain —
# a mismatch fails here rather than being papered over. CI's "Go version
# consistency" step exists to catch that drift before it reaches this file.
FROM golang:1.25-bookworm AS build

ARG SERVICE
ARG VERSION=dev
WORKDIR /src

# Every module's manifest, not just the one being built.
#
# go.work lists all five modules and the toolchain refuses to load the
# workspace if any `use` directory is missing its go.mod — even when only one
# service is being compiled. The manifests are a few hundred bytes each, and
# copying them before the source keeps the dependency layer cached
# independently of code changes.
COPY services/go.work services/go.work.sum* ./services/
COPY services/pkg/go.mod services/pkg/go.sum ./services/pkg/
COPY services/upload-service/go.mod services/upload-service/go.sum ./services/upload-service/
COPY services/transcode-service/go.mod services/transcode-service/go.sum ./services/transcode-service/
COPY services/engagement-service/go.mod services/engagement-service/go.sum ./services/engagement-service/
COPY services/feed-service/go.mod services/feed-service/go.sum ./services/feed-service/
RUN cd services && go mod download all

COPY services/pkg ./services/pkg
COPY services/${SERVICE} ./services/${SERVICE}

# CGO off produces a static binary, which is what lets the runtime stage be
# distroless static rather than a full glibc base.
RUN cd services/${SERVICE} && \
    CGO_ENABLED=0 GOOS=linux go build \
      -trimpath \
      -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/server ./cmd/server

# ---- runtime ----
# Distroless: no shell, no package manager, nothing for an attacker who lands
# code execution to pivot with.
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=build /out/server /server

USER nonroot:nonroot
EXPOSE 8080 9090

ENTRYPOINT ["/server"]
