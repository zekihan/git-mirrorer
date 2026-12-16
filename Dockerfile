FROM --platform=$BUILDPLATFORM golang:1.27.5-alpine@sha256:e721a25341dede69b3663852da9a94e5e0fba7441ec4408b562b50aff5a41523 AS build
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

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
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
