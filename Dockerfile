# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

FROM --platform=$BUILDPLATFORM golang:1.27.5@sha256:3e9fdd830830e9c6005d172aefd8a14aa1fd193c9975c6cb244b7810173f6d1a AS build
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
    go build ${RHIZA_OBJSTORE_TAGS:+-tags="$RHIZA_OBJSTORE_TAGS"} -trimpath -ldflags="-s -w -buildid=" -o /out/beesuh ./cmd/beesuh \
    && mkdir -p /out/app /out/data \
    && printf 'root:x:0:0:root:/root:/sbin/nologin\nnobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin\nbeesuh:x:10001:10001:beesuh:/app:/sbin/nologin\nnonroot:x:65532:65532:nonroot:/home/nonroot:/sbin/nologin\n' > /out/passwd \
    && printf 'root:x:0:\nnobody:x:65534:\nbeesuh:x:10001:\nnonroot:x:65532:\n' > /out/group

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /out/passwd /etc/passwd
COPY --from=build /out/group /etc/group
COPY --from=build --chown=10001:10001 /out/app /app
COPY --from=build --chown=10001:10001 /out/data /data
COPY --from=build --chmod=0555 /out/beesuh /usr/local/bin/beesuh

USER beesuh
WORKDIR /app
EXPOSE 8080
ENTRYPOINT ["/usr/local/bin/beesuh"]
CMD ["-listen", "0.0.0.0:8080", "-data-dir", "/data"]
