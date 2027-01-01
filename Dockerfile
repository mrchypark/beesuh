# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
WORKDIR /src

COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG RHIZA_OBJSTORE_TAGS=
ARG CODEX_VERSION=
ARG CODEX_SHA256_AMD64=
ARG CODEX_SHA256_ARM64=
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build ${RHIZA_OBJSTORE_TAGS:+-tags="$RHIZA_OBJSTORE_TAGS"} -trimpath -ldflags="-s -w -buildid=" -o /out/bin/beesuh ./cmd/beesuh \
    && chmod 0555 /out/bin/beesuh \
    && if [ -n "$CODEX_VERSION" ]; then \
         case "$TARGETARCH" in \
           amd64) CODEX_TRIPLE="x86_64-unknown-linux-musl"; CODEX_SHA256="$CODEX_SHA256_AMD64" ;; \
           arm64) CODEX_TRIPLE="aarch64-unknown-linux-musl"; CODEX_SHA256="$CODEX_SHA256_ARM64" ;; \
           *) echo "unsupported TARGETARCH for codex: $TARGETARCH" >&2; exit 1 ;; \
         esac \
         && test -n "$CODEX_SHA256" \
         && mkdir -p /tmp/codex-unpack \
         && curl -fsSL -o /tmp/codex.tar.gz "https://github.com/openai/codex/releases/download/${CODEX_VERSION}/codex-${CODEX_TRIPLE}.tar.gz" \
         && printf '%s  /tmp/codex.tar.gz\n' "$CODEX_SHA256" | sha256sum -c - \
         && tar -xzf /tmp/codex.tar.gz -C /tmp/codex-unpack \
         && (if [ -f "/tmp/codex-unpack/codex-${CODEX_TRIPLE}" ]; then mv "/tmp/codex-unpack/codex-${CODEX_TRIPLE}" /out/bin/codex; else mv /tmp/codex-unpack/codex /out/bin/codex; fi) \
         && chmod 0555 /out/bin/codex \
         && rm -rf /tmp/codex.tar.gz /tmp/codex-unpack; \
       fi \
    && mkdir -p /out/app /out/data \
    && printf 'root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin\nbeesuh:x:10001:10001:beesuh:/app:/sbin/nologin\nnonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin\n' > /out/passwd \
    && printf 'root:x:0:\nnobody:x:65534:\nbeesuh:x:10001:\nnonroot:x:65532:\n' > /out/group

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/passwd /etc/passwd
COPY --from=build /out/group /etc/group
COPY --from=build --chown=10001:10001 /out/app /app
COPY --from=build --chown=10001:10001 /out/data /data
COPY --from=build /out/bin/ /usr/local/bin/

USER beesuh
WORKDIR /app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/beesuh"]
CMD ["-listen", "0.0.0.0:8080", "-data-dir", "/data"]
