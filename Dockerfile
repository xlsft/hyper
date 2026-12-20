# syntax=docker/dockerfile:1
FROM --platform=$BUILDPLATFORM golang:1.26-trixie AS build
ARG TARGETARCH
ARG TARGETOS
WORKDIR /src
COPY go.mod go.sum ./
RUN test "$TARGETOS/$TARGETARCH" = linux/amd64 && go mod download
COPY gen ./gen
COPY internal ./internal
COPY cmd ./cmd
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/hyper ./cmd/hyper

FROM debian:trixie-slim
LABEL org.opencontainers.image.source="https://github.com/xlsft/hyper"
RUN apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    ca-certificates curl dnsmasq-base genisoimage iproute2 nftables tini \
    libvirt-clients libvirt-daemon-driver-network libvirt-daemon-driver-qemu \
    libvirt-daemon-driver-storage qemu-system-x86 qemu-utils \
    && rm -rf /var/lib/apt/lists/*
COPY --from=build /out/hyper /usr/local/bin/hyper
COPY deploy/network.xml deploy/firewall.nft /usr/local/share/hyper/
COPY --chmod=755 deploy/entrypoint.sh /usr/local/bin/hyper-entrypoint
HEALTHCHECK --interval=10s --timeout=4s --start-period=45s --retries=3 \
    CMD curl -fsS --unix-socket /run/hyper/hyper.sock http://localhost/healthz >/dev/null && virsh -c qemu:///system list >/dev/null
ENTRYPOINT ["/usr/bin/tini", "--", "/usr/local/bin/hyper-entrypoint"]
