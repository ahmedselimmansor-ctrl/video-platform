# Shared build for every Go service.
#   docker build -f services/Dockerfile.go --build-arg SERVICE=upload-service .
#
# The build context is the repo root so the Go workspace and the shared pkg
# module are both visible.

# ---- build ----
FROM golang:1.24-bookworm AS build

ARG SERVICE
ARG VERSION=dev
WORKDIR /src

# Copy manifests first so dependency download is cached independently of source
# changes — a one-line handler edit should not re-download the module graph.
COPY services/go.work services/go.work.sum* ./services/
COPY services/pkg/go.mod services/pkg/go.sum ./services/pkg/
COPY services/${SERVICE}/go.mod services/${SERVICE}/go.sum ./services/${SERVICE}/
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
