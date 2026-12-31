# syntax=docker/dockerfile:1
ARG GOLANG_VERSION=1.27

FROM scratch AS tailwind-amd64
ARG TAILWIND_VERSION
ADD --chmod=755 \
    --checksum=sha256:bb050edd13f15006d872a9bb1772b908618a8df6806d30bf095cba26a09e640b \
    https://github.com/tailwindlabs/tailwindcss/releases/download/v4.3.5/tailwindcss-linux-x64-musl /tailwindcss

FROM scratch AS tailwind-arm64
ARG TAILWIND_VERSION
ADD --chmod=755 \
    --checksum=sha256:564dad3028c029b0c69042c66a7a79873ed7289b73fcb7b37973fbf79cb9a32f \
    https://github.com/tailwindlabs/tailwindcss/releases/download/v4.3.5/tailwindcss-linux-arm64-musl /tailwindcss


FROM tailwind-${BUILDARCH} AS tailwind

FROM --platform=${BUILDPLATFORM} golang:${GOLANG_VERSION}-alpine AS builder
# This stage always runs on the build machine and cross-compiles, so anything executed
# here has to match BUILDARCH, not TARGETARCH.
ARG BUILDARCH
COPY --from=tailwind /tailwindcss /usr/local/bin/tailwindcss
RUN apk add --no-cache libstdc++ make git
RUN mkdir -p /stage/usr/bin /stage/data /stage/tv && \
    chown 65532:65532 /stage/data /stage/tv
WORKDIR /build
# Copy dependency files first for better caching
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# Copy source code
COPY --exclude=Dockerfile . .
# Declared this late so that the layers above are shared between target platforms.
ARG TARGETOS
ARG TARGETARCH
# Optional. When it's empty, make works the version out from the git tags.
ARG VERSION
# Build with Go module cache.  The target platform goes in BUILD_ENV, not the environment,
# because `go tool` would otherwise build templ and friends for the target too.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    make OUT=/stage/usr/bin/stagehand BUILD_ENV="GOOS=${TARGETOS} GOARCH=${TARGETARCH}" \
    ${VERSION:+VERSION="${VERSION}"}


# Only built by make binaries, which exports this stage's files to dist/.
FROM scratch AS binary
ARG TARGETOS
ARG TARGETARCH
COPY --from=builder /stage/usr/bin/stagehand /stagehand-${TARGETOS}-${TARGETARCH}


FROM gcr.io/distroless/static-debian13:nonroot
ARG BIN
COPY --from=builder /stage /
VOLUME /data
VOLUME /tv
EXPOSE 8088
ENV STAGEHAND_DATABASE_SQLITE_PATH=/data/db.sqlite
ENV STAGEHAND_MISC_LOGDIR=/dev/null
ENV STAGEHAND_MISC_TVDIR=/tv
ENV STAGEHAND_WEB_BIND_ADDRESS=0.0.0.0
ENTRYPOINT ["/usr/bin/stagehand"]
CMD ["run"]
