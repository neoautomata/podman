# Default pinned version (overridden via --build-arg during delayed updates).
ARG COREDNS_VERSION=1.12.1

FROM docker.io/coredns/coredns:${COREDNS_VERSION} AS coredns

FROM docker.io/library/alpine:3.25
RUN apk add --no-cache ca-certificates
COPY --from=coredns /coredns /coredns
EXPOSE 53 53/udp
ENTRYPOINT ["/coredns"]
