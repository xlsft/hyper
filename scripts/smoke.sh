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
