<p align="center">
  <img src="assets/banner.svg" alt="xlsft&#96;s hyper. Virtual machines, embedded." width="100%">
</p>

[![CI](https://github.com/xlsft/hyper/actions/workflows/ci.yml/badge.svg)](https://github.com/xlsft/hyper/actions/workflows/ci.yml)
[![Linux amd64](https://img.shields.io/badge/linux-amd64-2b7fff)](https://github.com/xlsft/hyper/pkgs/container/hyper)
[![MIT](https://img.shields.io/badge/license-MIT-2b7fff)](LICENSE)

**xlsft\`s hyper** runs Linux virtual machines for your application. One container bundles QEMU, libvirt and a Go service. Your application uses [Connect RPC](proto/hyper/v1/hyper.proto) to create guests from local QCOW2 images, start and stop them, read metrics and release their disks.

Hyper manages one Linux amd64 node. Your application decides who can request a VM, where to place it and how much capacity to reserve. Each guest boots its own kernel using the host's KVM device.

## Run a node

Use a dedicated Linux amd64 machine with Docker Engine, Compose v2, hardware virtualization and working KVM. A virtualized host also needs nested virtualization.

```sh
git clone https://github.com/xlsft/hyper.git
cd hyper
test -c /dev/kvm && test -c /dev/net/tun
docker compose up -d --wait
sudo curl -f --unix-socket ./run/hyper.sock http://localhost/healthz
```

The default [Compose configuration](compose.yaml) uses `ghcr.io/xlsft/hyper:latest`. To pin a build, set `HYPER_IMAGE=ghcr.io/xlsft/hyper:sha-<full-commit>` in your environment. To build locally, run `docker build --platform linux/amd64 -t hyper:local .` and use `HYPER_IMAGE=hyper:local docker compose up -d --wait`.

## Boot a guest

Start with a trusted amd64 Linux cloud image that supports BIOS boot, VirtIO and NoCloud. Verify the publisher's checksum and signature before importing it. The example assumes a standalone QCOW2 file named `base.qcow2` with a virtual size no larger than 32 GiB.

```sh
docker compose cp base.qcow2 hyper:/var/lib/hyper/images/base-v1.qcow2
docker compose exec hyper chmod 0444 /var/lib/hyper/images/base-v1.qcow2

rpc() {
  sudo curl --fail-with-body -sS --unix-socket ./run/hyper.sock \
    -H 'Content-Type: application/json' --data "$2" \
    "http://localhost/hyper.v1.HyperService/$1"
  echo
}

rpc ListImages '{}'
rpc CreateInstance '{"id":"demo","imageId":"base-v1","vcpu":2,"ramMib":2048,"diskGib":32}'
rpc StartInstance '{"id":"demo"}'
rpc GetInstance '{"id":"demo"}'
rpc GetMetrics '{"id":"demo"}'
```

Creation defines a powered-off domain and writes a private copy-on-write disk and a NoCloud seed. The default guest configuration disables SSH. For your own guest agent, pass a trusted cloud-init document as base64 in `userData`. It replaces the default user data and can run as root in the guest. Keep secrets out of the seed and apply your own guest access policy.

```sh
rpc StopInstance '{"id":"demo"}'
rpc GetInstance '{"id":"demo"}'
```

Shutdown is asynchronous. Wait for `shut off` before calling `rpc DeleteInstance '{"id":"demo"}'`. Deleting a guest permanently removes its private disk. Forced stop is equivalent to cutting power.

## Embed in Go

The [generated client](gen/hyper/v1/hyperv1connect) accepts any Connect HTTP client. To use the local socket from an application with access to the runtime directory:

```go
import (
    "context"
    "net"
    "net/http"

    "connectrpc.com/connect"
    v1 "github.com/xlsft/hyper/gen/hyper/v1"
    "github.com/xlsft/hyper/gen/hyper/v1/hyperv1connect"
)

func list(ctx context.Context, socket string) ([]*v1.Instance, error) {
    transport := &http.Transport{
        DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
            return (&net.Dialer{}).DialContext(ctx, "unix", socket)
        },
    }
    defer transport.CloseIdleConnections()
    client := hyperv1connect.NewHyperServiceClient(&http.Client{Transport: transport}, "http://localhost")
    res, err := client.ListInstances(ctx, connect.NewRequest(&v1.ListInstancesRequest{}))
    if err != nil {
        return nil, err
    }
    return res.Msg.Instances, nil
}
```

## Operations

- **Management.** The root-only Unix socket is the default. To enable remote management, mount your certificates read-only, set `HYPER_LISTEN` to a TCP address such as `:8443`, and set `HYPER_TLS_CERT`, `HYPER_TLS_KEY` and `HYPER_TLS_CA` to paths in the container. Publish the port only on a private management interface. TLS 1.3 and a verified client certificate are required. Use a dedicated client CA. Every accepted client has full control of the node.
- **Storage.** The only driver is local QCOW2. Keep the `data`, `domains` and `state` volumes together and use one writer. Never replace or remove a base image referenced by an overlay. Import a new version under a fresh name. Reserve space for disk growth, metadata and managed saves. Monitor free space on the host.
- **Network.** The container uses `NET_ADMIN` in its own namespace. The guest bridge provides DHCP, DNS and outbound IPv4 NAT on `192.168.122.0/24`. Use a non-overlapping Docker subnet and a single uplink on eth0. The bundled rules block direct guest-to-guest forwarding, private IPv4 destinations and unsolicited inbound forwarding. Do not use host networking.
- **Restarts.** Stopping the container stops QEMU. On graceful shutdown Hyper attempts to save running guests and resume them at startup. Crashes and timeouts can lose guest memory. Shut guests down before upgrades or CPU changes.
- **Isolation.** The API and libvirt run as root in the container. QEMU drops privileges. Per-guest cgroup controllers and nested libvirt mount namespaces are disabled. Keep the Docker socket and the management socket out of guests. Evaluate isolation and quotas before considering untrusted workloads.
- **Metrics.** Sample the CPU time counter twice and divide its delta by elapsed nanoseconds to get cores used. Memory falls back to QEMU RSS when guest statistics are unavailable. Disk allocation counts the private overlay, excluding the shared base.

## Development

Use Go 1.26, Buf 1.59.0, protoc-gen-go 1.36.12 and protoc-gen-connect-go 1.21.1. Run `make generate` after editing protobuf, then `make check-generated` and `make test`. Install qemu-utils and genisoimage to include the disk integration test.

The [CI workflow](.github/workflows/ci.yml) checks every handwritten Go statement under the race detector with `make coverage`. The KVM smoke test exercises a blank VM, then boots a checksum-pinned Debian 12 image twice to verify NoCloud, outbound HTTPS, live metrics and disk persistence. Run `HYPER_CLOUD_BOOT=1 scripts/smoke.sh hyper:local` on a KVM host with Docker Compose, Bash, jq and GNU base64. The test downloads the guest image into a disposable volume. Successful main and version-tag builds publish the tested container.

[MIT](LICENSE) © xlsft. Bundled third-party programs retain their respective licenses.
