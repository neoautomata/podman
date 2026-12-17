FROM docker.io/library/golang:1.26-alpine AS builder
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/phonemon-server ./cmd/phonemon-server

FROM docker.io/library/alpine:3.21
RUN apk add --no-cache ca-certificates
COPY --from=builder /out/phonemon-server /usr/local/bin/phonemon-server
ENTRYPOINT ["/usr/local/bin/phonemon-server"]
