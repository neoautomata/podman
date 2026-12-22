FROM docker.io/library/golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/brd ./cmd/brd

FROM docker.io/library/alpine:3.21
RUN apk add --no-cache ca-certificates chromium font-dejavu font-noto font-noto-emoji tzdata \
    && addgroup -g 10001 -S app \
    && adduser -u 10001 -S -G app -h /data -D app \
    && mkdir -p /data \
    && chown 10001:10001 /data
COPY --from=builder /out/brd /usr/local/bin/brd
ENV HOME=/data
USER 10001:10001
ENTRYPOINT ["/usr/local/bin/brd"]
