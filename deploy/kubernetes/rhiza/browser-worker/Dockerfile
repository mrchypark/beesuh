# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.27.5 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG RHIZA_OBJSTORE_TAGS=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build ${RHIZA_OBJSTORE_TAGS:+-tags="$RHIZA_OBJSTORE_TAGS"} -p 1 -trimpath -ldflags="-s -w -buildid=" -o /out/beesuh ./cmd/beesuh

FROM lightpanda/browser@sha256:5155055fcc17f274052b39b434eb34857fb6874bc5883ddce229168becbb0910
COPY --from=build /out/beesuh /usr/local/bin/beesuh
# The repository's .dockerignore deliberately excludes deploy/.
COPY --from=worker-launcher --chmod=0555 /launch.sh /usr/local/bin/launch-worker
ENV HOME=/tmp LIGHTPANDA_DISABLE_TELEMETRY=true
WORKDIR /tmp
USER 10001:10001
STOPSIGNAL SIGTERM
ENTRYPOINT ["/bin/sh", "/usr/local/bin/launch-worker"]
