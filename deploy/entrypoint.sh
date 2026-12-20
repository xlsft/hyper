#!/bin/bash
set -euo pipefail
export LC_ALL=C LIBVIRT_DEFAULT_URI=qemu:///system
for device in /dev/kvm /dev/net/tun; do
  [[ -c "$device" ]] || { echo "Hyper requires $device" >&2; exit 1; }
done

install -d -m 0711 /var/lib/hyper /var/lib/hyper/instances
install -d -m 0755 /var/lib/hyper/images /run/libvirt
install -d -m 0700 /run/hyper
# Keep libvirt in the container's mount namespace and cgroup. The QEMU
# process still drops privileges. Match the kernel device GID across distros.
cat >/etc/libvirt/qemu.conf <<CONFIG
user = "libvirt-qemu"
group = "+$(stat -c %g /dev/kvm)"
dynamic_ownership = 1
remember_owner = 0
security_driver = "none"
namespaces = []
cgroup_controllers = []
CONFIG
cat >/etc/libvirt/libvirtd.conf <<'CONFIG'
auth_unix_rw = "none"
auth_unix_ro = "none"
unix_sock_rw_perms = "0700"
unix_sock_ro_perms = "0700"
listen_tcp = 0
listen_tls = 0
CONFIG

# Docker makes /proc/sys read-only. Give libvirt an existing NAT bridge
# rather than having the network driver change per-bridge sysctls.
nft -f /usr/local/share/hyper/firewall.nft
ip link add virbr0 type bridge
ip addr add 192.168.122.1/24 dev virbr0
ip link set virbr0 up
dnsmasq --keep-in-foreground --conf-file=/dev/null --interface=virbr0 \
  --except-interface=lo --bind-interfaces --dhcp-range=192.168.122.2,192.168.122.254,12h \
  --dhcp-leasefile=/var/lib/libvirt/hyper.leases --pid-file=/run/libvirt/hyper-dns.pid &
dns=$!
virtlogd &
log=$!
libvirtd &
virt=$!
for attempt in {1..50}; do
  if virsh list >/dev/null 2>&1; then break; fi
  kill -0 "$virt"
  sleep 0.2
done
if ! virsh net-info default >/dev/null 2>&1; then
  virsh net-define /usr/local/share/hyper/network.xml
fi
if ! virsh net-list --name | grep -qx default; then virsh net-start default; fi

owned() {
  [[ $1 == hyper-?* ]] && virsh metadata "$1" --uri urn:xlsft:hyper:v1 >/dev/null 2>&1
}
# A managed save is also the durable record of which guests to resume.
while read -r vm; do
  if owned "$vm"; then virsh start "$vm"; fi
done < <(virsh list --all --with-managed-save --name)

hyper "$@" &
api=$!
shutdown() {
  trap - TERM INT
  kill -TERM "$api" 2>/dev/null || true
  wait "$api" || true
  while read -r vm; do
    if owned "$vm"; then
      virsh managedsave "$vm" || echo "Failed to save $vm; check storage and guest state" >&2
    fi
  done < <(virsh list --name)
  kill -TERM "$virt" "$dns" "$log" 2>/dev/null || true
  wait || true
}
trap 'shutdown; exit 0' TERM INT
wait -n "$api" "$virt" "$log" "$dns" || true
echo 'A Hyper service exited unexpectedly' >&2
shutdown
exit 1
