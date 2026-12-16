FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS build
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd ./cmd
COPY internal ./internal
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /git-mirrorer ./cmd/git-mirrorer

FROM alpine:3.25.1@sha256:d9cf96350ec9866cddd85dd2e5aabdde338cd3171de5cac73f2d3f02f3eb21e6
RUN apk add --no-cache ca-certificates git git-lfs openssh-client tini \
    && apk upgrade --no-cache git \
    && addgroup -g 25090 git-mirrorer \
    && adduser -D -u 25090 -G git-mirrorer -h /home/git-mirrorer git-mirrorer \
    && mkdir -p /data/.git-mirrorer \
    && chown -R 25090:25090 /data
COPY --from=build /git-mirrorer /usr/local/bin/git-mirrorer
USER 25090:25090
WORKDIR /data
# git-mirrorer kills timed-out Git process groups; tini reaps helpers orphaned by them.
ENTRYPOINT ["/sbin/tini", "--", "git-mirrorer"]
CMD ["--config", "/data/git-mirrorer.yaml"]
LABEL org.opencontainers.image.source="https://github.com/zekihan/git-mirrorer" \
      org.opencontainers.image.licenses="AGPL-3.0" \
      org.opencontainers.image.title="Git Mirrorer" \
      org.opencontainers.image.description="One-shot replication of Git repositories"
