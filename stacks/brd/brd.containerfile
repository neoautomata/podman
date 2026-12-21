FROM docker.io/library/golang:1.27-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/brd ./cmd/brd

FROM docker.io/library/alpine:3.21
RUN apk add --no-cache ca-certificates chromium font-dejavu font-noto font-noto-emoji tzdata
COPY --from=builder /out/brd /usr/local/bin/brd
ENTRYPOINT ["/usr/local/bin/brd"]
