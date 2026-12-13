# Build stage using the official Caddy builder image.
FROM docker.io/caddy:builder AS builder
RUN xcaddy build \
  --with github.com/caddy-dns/cloudflare \
  --with github.com/greenpau/caddy-security \
  --with github.com/mholt/caddy-l4

# Final stage.
FROM docker.io/caddy:latest

RUN apk add --no-cache ca-certificates tailscale wireguard-tools

COPY --from=builder /usr/bin/caddy /usr/bin/caddy
