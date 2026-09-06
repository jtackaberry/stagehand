ARG GOLANG_VERSION=1.27.0
ARG BIN=stagehand

FROM --platform=${BUILDPLATFORM} golang:${GOLANG_VERSION}-alpine AS builder
ARG BIN
ARG TARGETARCH
ARG TARGETOS
ENV GOOS=${TARGETOS:-linux}
ENV GOARCH=${TARGETARCH:-amd64}
RUN apk add --no-cache make build-base
RUN wget "https://github.com/tailwindlabs/tailwindcss/releases/download/v4.3.3/tailwindcss-linux-x64-musl" -O /usr/local/bin/tailwindcss && \
    chmod +x /usr/local/bin/tailwindcss

WORKDIR /build

# Copy dependency files first for better caching
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    go mod download

# Copy source code
COPY . .

# Build with Go module cache
RUN --mount=type=cache,target=/go/pkg/mod \
    make OUT=/tmp/${BIN}

FROM gcr.io/distroless/static-debian12
ARG BIN
COPY --from=builder /tmp/${BIN} /usr/bin/${BIN}
ENTRYPOINT ["/usr/bin/${BIN}"]
CMD ["serve"]
