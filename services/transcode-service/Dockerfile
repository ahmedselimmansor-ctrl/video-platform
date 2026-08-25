# transcode-service needs ffprobe on PATH to verify that an uploaded file is
# actually video, so it cannot use the shared distroless static image.
#
# Note that ffprobe here only *reads metadata* from untrusted input. The actual
# decoding of untrusted media happens on Google's infrastructure via the
# Transcoder API, never in this container — see docs/adr/0003-transcoder-api.md.

FROM golang:1.24-bookworm AS build

ARG VERSION=dev
WORKDIR /src

COPY services/go.work services/go.work.sum* ./services/
COPY services/pkg/go.mod services/pkg/go.sum ./services/pkg/
COPY services/transcode-service/go.mod services/transcode-service/go.sum ./services/transcode-service/
RUN cd services && go mod download all

COPY services/pkg ./services/pkg
COPY services/transcode-service ./services/transcode-service

RUN cd services/transcode-service && \
    CGO_ENABLED=0 GOOS=linux go build \
      -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
      -o /out/server ./cmd/server

FROM debian:bookworm-slim

RUN apt-get update \
 && apt-get install -y --no-install-recommends ffmpeg ca-certificates \
 && rm -rf /var/lib/apt/lists/* \
 && useradd --system --uid 65532 --no-create-home nonroot

COPY --from=build /out/server /server

USER 65532:65532
EXPOSE 8080 9090

ENTRYPOINT ["/server"]
