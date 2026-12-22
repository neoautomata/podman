FROM docker.io/library/golang:1.27-alpine AS builder
ARG BUILD_VERSION=""
WORKDIR /src

RUN apk add --no-cache gcc musl-dev

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN set -eu; \
    VER="${BUILD_VERSION:-$(date -u +%Y.%m.%d_%H%M)}"; \
    CGO_ENABLED=1 go build -trimpath -tags netgo,osusergo \
      -ldflags="-s -w -extldflags '-static' -X github.com/neoautomata/moneytracker/internal/version.buildVersion=${VER}" \
      -o /out/moneytracker ./cmd/moneytracker

FROM docker.io/library/alpine:3.21
RUN apk add --no-cache ca-certificates \
    && addgroup -g 10001 -S app \
    && adduser -u 10001 -S -G app -h /data -D app \
    && mkdir -p /data \
    && chown 10001:10001 /data
COPY --from=builder /out/moneytracker /usr/local/bin/moneytracker
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/moneytracker"]
