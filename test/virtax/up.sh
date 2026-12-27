#!/usr/bin/env bash
# Puts a virtax cluster of one node on THIS host, with forkmount in it. For a host that is thrown away afterwards, such as
# a runner of GitHub: virtax cannot be uninstalled, and this changes the host's ssh, sysctl and firewall settings.
#
#   test/virtax/up.sh && source .virtax/env
#
# It needs x86-64, /dev/kvm, a kernel of 6.17 or later, Docker, jq, and sudo without a password.
set -euo pipefail
cd "$(dirname "$0")/../.."

VERSION=${VIRTAX_VERSION:-0.1.22}
releases=https://storage.googleapis.com/virtax-releases
at=10.64.255.211 # where machines find the host service

fail() { echo "up: $*" >&2; exit 1; }
[ "$(uname -sm)" = "Linux x86_64" ] || fail "this is $(uname -sm), not x86-64 Linux"
[ -e /dev/kvm ] || fail "there is no /dev/kvm"
sudo -n true || fail "sudo wants a password"

# Images come from a registry on Docker's own bridge, which only this host reaches.
bridge=$(docker network inspect bridge --format '{{(index .IPAM.Config 0).Gateway}}')
registry=$bridge:5000
docker inspect forkmount-registry >/dev/null 2>&1 ||
    docker run -d --name forkmount-registry -p 127.0.0.1:5000:5000 -p "$registry:5000" registry:2 >/dev/null
image() { # NAME TARGET: builds it, and says where virtax finds it
    docker build -q --provenance=false --target "$2" -t "127.0.0.1:5000/$1" . >/dev/null
    docker push -q "127.0.0.1:5000/$1" >/dev/null
    echo "$registry/$1@$(docker inspect "127.0.0.1:5000/$1" --format '{{index .RepoDigests 0}}' | sed 's/.*@//')"
}
forkmount=$(image forkmount forkmount)
tools=$(image tools tools)

umask 077
mkdir -p .virtax/bin
cd .virtax
for file in virtax-install-linux-x86_64 vx-linux-x86_64.tar.gz SHA256SUMS; do
    curl -fsSL --retry 3 -o "$file" "$releases/releases/$VERSION/$file"
done
grep -E ' \*?(virtax-install-linux-x86_64|vx-linux-x86_64\.tar\.gz)$' SHA256SUMS >wanted
[ "$(wc -l <wanted)" = 2 ] || fail "SHA256SUMS does not have both files"
sha256sum -c wanted
install -m 755 virtax-install-linux-x86_64 bin/virtax-install
tar -xzf vx-linux-x86_64.tar.gz -C bin vx

route=$(ip -4 -json route get 1.1.1.1)
card=$(jq -r '.[0].dev' <<<"$route")
address=$(jq -r '.[0].prefsrc' <<<"$route")

# virtax-install reaches every node by ssh, this one too.
mkdir -p ~/.ssh
[ -f ~/.ssh/id_ed25519 ] || ssh-keygen -q -t ed25519 -N '' -f ~/.ssh/id_ed25519
grep -qxFf ~/.ssh/id_ed25519.pub ~/.ssh/authorized_keys 2>/dev/null || cat ~/.ssh/id_ed25519.pub >>~/.ssh/authorized_keys
chmod go-w ~
sudo systemctl start ssh
ssh-keyscan -H "$address" >>~/.ssh/known_hosts 2>/dev/null
ssh -o BatchMode=yes "$USER@$address" true || fail "no ssh to $USER@$address"

# Docker drops what it does not know, and a strict rp_filter drops what comes from machines.
sudo sysctl -qw net.ipv4.conf.all.rp_filter=2
sudo iptables -I FORWARD -s 10.64.0.0/10 -j ACCEPT
sudo iptables -I FORWARD -d 10.64.0.0/10 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT

cat >cluster.toml <<TOML
[release]
url = "$releases"
version = "$VERSION"

[cluster]
ssh = "$USER@$address"
at = "$address"
name_servers = ["1.1.1.1", "8.8.8.8"]

[[cluster.host_services]]
name = "forkmount"
at = "$at"
image = "$forkmount"
config = { volumes = { team = { limit_mib = 4096 } } }

[[cluster.guest_services]]
name = "forkmount"
image = "$forkmount"
command = ["/forkmount", "guest"]
hooks = ["before-capture", "after-start-from-point", "after-wake"]

[[cluster.ranges]]
name = "ports"
use = "ports"
blocks = ["$address/32"]
only = [{ from = 30000, to = 32767 }]

[[cluster.ranges]]
name = "hosts"
use = "hosts"
blocks = ["$address/32"]

[cluster.worker]
outside = "$card"

[[control]]
name = "ctl-0"

[[worker]]
name = "worker-0"

[worker.storage.pools.local]
file = "/var/lib/virtax/pool.img"
size = "64GiB"

[[ingress]]
name = "ingress-0"
addresses = ["$address"]
TOML
bin/virtax-install up cluster.toml

cat >env <<ENV
export VIRTAX_API=$address
export VIRTAX_API_KEY="\$(cat "$PWD/.virtax-state/api-key")"
export PATH="$PWD/bin:\$PATH"
export FORKMOUNT_SERVER=$at
export FORKMOUNT_TOOLS=$tools
ENV
# shellcheck disable=SC1091
source ./env
# virtax fetches from a private address only when it has credentials for it.
printf none | vx registry-credential create "$registry" --username none --password-stdin >/dev/null

service=/var/lib/virtax/services/host/forkmount
for _ in $(seq 90); do
    sudo "$service/files/forkmount" ctl list 2>/dev/null && exit
    sleep 1
done
sudo cat "$service/log" || true
fail "the host service did not start"
