# Default pinned versions (overridden via --build-arg during delayed updates).
ARG CADDY_VERSION=2.11.9
ARG CF_DNS_VERSION=v0.2.4
ARG CADDY_SECURITY_VERSION=v1.8.1
ARG CADDY_L4_VERSION=v0.1.3

# Build stage uses the pinned official Caddy builder image.
FROM docker.io/caddy:${CADDY_VERSION}-builder AS builder
ARG CF_DNS_VERSION
ARG CADDY_SECURITY_VERSION
ARG CADDY_L4_VERSION
RUN xcaddy build \
  --with github.com/caddy-dns/cloudflare@${CF_DNS_VERSION} \
  --with github.com/greenpau/caddy-security@${CADDY_SECURITY_VERSION} \
  --with github.com/mholt/caddy-l4@${CADDY_L4_VERSION}

# Final stage uses the pinned official Caddy Alpine image.
FROM docker.io/caddy:${CADDY_VERSION}-alpine

RUN apk add --no-cache ca-certificates

COPY --from=builder /usr/bin/caddy /usr/bin/caddy
