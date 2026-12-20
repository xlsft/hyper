#!/usr/bin/env bash
# Start a disposable node and exercise a blank guest through the public API.
set -euo pipefail
cd "$(dirname "$0")/.."

export HYPER_IMAGE=${1:?Pass a locally built image tag}
HYPER_RUN_DIR=$(mktemp -d)
export HYPER_RUN_DIR
export COMPOSE_PROJECT_NAME="hyper-smoke-$$"

cleanup() {
  if [[ $? -ne 0 ]]; then
    docker compose logs --no-color || true
  fi
  docker compose down -v --timeout 20 || true
  rmdir "$HYPER_RUN_DIR" || true
}
trap cleanup EXIT

test -c /dev/kvm
test -c /dev/net/tun
docker compose up --pull never --no-build -d --wait --wait-timeout 90
node() {
  docker compose exec -T hyper "$@"
}
rpc() {
  node curl --silent --show-error --fail-with-body --max-time 30 \
    --unix-socket /run/hyper/hyper.sock -H 'Content-Type: application/json' \
    --data "$2" "http://localhost/hyper.v1.HyperService/$1"
}

node virsh -c qemu:///system list --all
node qemu-img create -f qcow2 /var/lib/hyper/images/test.qcow2 64M
rpc ListInstances '{}'
rpc CreateInstance '{"id":"smoke","imageId":"test","vcpu":1,"ramMib":512,"diskGib":1}'
rpc ListInstances '{}' | jq -e '.instances | any(.id == "smoke")'
rpc StartInstance '{"id":"smoke"}'
node virsh -c qemu:///system list --id | grep -Eq '[0-9]+'
rpc StopInstance '{"id":"smoke","force":true}'
rpc DeleteInstance '{"id":"smoke"}'
rpc ListInstances '{}' | jq -e '(.instances // []) | length == 0'

if [[ ${HYPER_CLOUD_BOOT:-0} == 1 ]]; then
  # Pin both the version and digest. Never boot an unverified download.
  image=debian-12-genericcloud-amd64-20261217-2695.qcow2
  sha=13fdbdd402156a8ba32e985c5fdf25288d6be4e0adb24a99ae3201335d0ccc960cdb484dcb9378ed7706cf56f3294bba74a4e81e2def278f3e7881abbd16d368
  base=https://cloud.debian.org/images/cloud/bookworm/20261217-2695
  node curl --fail --silent --show-error --location --retry 3 --max-time 180 \
    "$base/$image" -o /var/lib/hyper/images/debian.qcow2
  echo "$sha  /var/lib/hyper/images/debian.qcow2" | node sha512sum --check
  node chmod 0444 /var/lib/hyper/images/debian.qcow2
  rpc ListImages '{}' | jq -e '.imageIds | index("debian") != null'
  rpc CreateInstance "$(jq -nc --arg seed "$(base64 -w0 scripts/guest.yaml)" \
    '{id:"hypercheck",imageId:"debian",vcpu:2,ramMib:2048,diskGib:8,userData:$seed}')"
  id='{"id":"hypercheck"}'
  # Capture this disposable guest console without exposing a TCP console.
  node virsh dumpxml --inactive hyper-hypercheck |
    sed 's|<devices>|<devices><serial type="file"><source path="/tmp/boot.log"/><target port="0"/></serial>|' |
    node virsh define /dev/stdin
  for boot in 1 2; do
    rpc StartInstance "$id"
    for attempt in {1..120}; do
      if rpc GetMetrics "$id" | jq -e '(.cpuTimeNs | tonumber) > 0 and (.memoryBytes | tonumber) > 0 and (.capacityBytes | tonumber) == 8589934592' >/dev/null; then
        break
      fi
      sleep 1
    done
    rpc GetMetrics "$id" | jq -e '(.cpuTimeNs | tonumber) > 0 and (.memoryBytes | tonumber) > 0 and (.capacityBytes | tonumber) == 8589934592'
    # Only the guest script powers off after testing the network and disk.
    for attempt in {1..120}; do
      state=$(rpc GetInstance "$id" | jq -r .instance.state)
      if [[ "$state" == "shut off" ]]; then break; fi
      if node grep -q hyper-probe-failed /tmp/boot.log; then break; fi
      sleep 2
    done
    [[ "$state" == "shut off" ]] || {  node tail -90 /tmp/boot.log; echo "Guest failed on boot $boot: $state" >&2; exit 1; }
    disk=/var/lib/hyper/instances/hypercheck/disk.qcow2
    node qemu-img check "$disk"
    # Stream the sparse raw disk without mounting a guest filesystem on the runner.
    node qemu-img convert -f qcow2 -O raw "$disk" /tmp/proof.raw
    node sh -ec 'LC_ALL=C tr "\000" "\n" </tmp/proof.raw | grep -aFq "$1"' sh "hyper-pass-$boot"
    node rm /tmp/proof.raw
  done
  rpc DeleteInstance "$id"
fi
