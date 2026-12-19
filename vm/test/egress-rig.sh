#!/usr/bin/env bash
# Local test rig for the devvm egress stack — NO Incus, NO KVM needed.
#
# Stands up what the Linux driver gives a guest, on any Linux box (including
# inside a devvm guest, or a CI runner):
#   - a bridge with the proxy IP on it            (Incus: the devvm bridge)
#   - a network namespace on that bridge          (Incus: the guest VM)
#   - a second namespace on a dvmp-* bridge       (Incus: another project's VM)
#   - an allowlist-only dnsmasq on the bridge IP  (Incus: its own dnsmasq + raw.dnsmasq)
#   - the real host installer, Go network helper and HAProxy configuration
#
# So everything egress-related is the production code path; only the Incus
# plumbing (network create, raw.dnsmasq) is replaced.
#
#   sudo vm/test/egress-rig.sh up /path/to/devvm-host-network
#   sudo vm/test/egress-rig.sh run CMD   # run CMD as the "guest"
#   sudo vm/test/egress-rig.sh run2 CMD  # run CMD as a guest of another project
#   sudo vm/test/egress-rig.sh down      # remove everything it made
#
# Uses its own names/subnet so it can't collide with a real devvm bridge.
# Needs: haproxy nftables dnsmasq-base iproute2 curl (and systemd, for the
# devvm-proxy unit). It installs the egress files to /usr/local/lib/devvm and
# /etc/devvm like a real host, so it REFUSES to run on a machine that already
# has a devvm install it didn't make (it would overwrite and then remove it).
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root: sudo $0 $*" >&2; exit 1; }
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"; VM="$(dirname "$HERE")"

export DEVVM_NET="${RIG_NET:-devvmrig0}"
export DEVVM_SUBNET="${RIG_SUBNET:-10.99.0.0/24}"
export DEVVM_PROXY_IP="${RIG_PROXY_IP:-10.99.0.1}"
GUEST_IP="${RIG_GUEST_IP:-10.99.0.2}"
RIG_V6="${RIG_V6:-fd00:99::1}"
RIG_HOSTPUB="${RIG_HOSTPUB:-192.0.9.1}"
NS=devvmrig
# A second project: its own dvmp-* bridge and /24, like a per-project Incus bridge.
NET2="${RIG_NET2:-dvmp-00000099}"
GW2="${RIG_GW2:-10.98.0.1}"
GUEST2_IP="${RIG_GUEST2_IP:-10.98.0.2}"
NS2=devvmrig2
RUN=/run/devvm-rig
MARK=/usr/local/lib/devvm/.egress-rig     # "this install belongs to the rig"
# Where the rig's dnsmasq forwards allowlisted names. Production uses 1.1.1.1;
# inside a devvm guest only the outer resolver is reachable, so default to
# whatever this machine resolves through.
UPSTREAM="${RIG_DNS_UPSTREAM:-$(awk '/^nameserver/{print $2; exit}' /run/systemd/resolve/resolv.conf 2>/dev/null || true)}"
UPSTREAM="${UPSTREAM:-1.1.1.1}"

# The HTTP/TLS origin only has a connected route back to the host. Its address
# is outside the production bogon list and exists only on this private link.
origin_ns=devvmrig-origin
origin_ip=192.0.9.6
remove_origin() {
  if [[ -e $RUN/owns-origin ]]; then
    ip netns pids "$origin_ns" | xargs -r kill || true
    ip netns del "$origin_ns"
    rm -f "$RUN/owns-origin"
  fi
}
fixture_origin() {
  # A persistent rig can outlive its short-lived TLS certificate.
  remove_origin
  ip netns add "$origin_ns"
  touch "$RUN/owns-origin"
  ip link add rigorigin0 type veth peer name eth0 netns "$origin_ns"
  ip addr add 192.0.9.5/30 dev rigorigin0
  ip link set rigorigin0 up
  ip -n "$origin_ns" addr add "$origin_ip/30" dev eth0
  ip -n "$origin_ns" link set eth0 up
  ip -n "$origin_ns" link set lo up
  mkdir -p "$RUN/www"
  echo fixture > "$RUN/www/index.html"
  openssl req -new -x509 -newkey rsa:2048 -nodes -days 1 \
    -subj /CN=allowed.test -addext subjectAltName=DNS:allowed.test \
    -keyout "$RUN/key" -out "$RUN/cert" >/dev/null 2>&1
  ip netns exec "$origin_ns" python3 -m http.server 80 --bind "$origin_ip" \
    --directory "$RUN/www" >"$RUN/http.log" 2>&1 </dev/null &
  ip netns exec "$origin_ns" openssl s_server -accept "$origin_ip:443" \
    -cert "$RUN/cert" -key "$RUN/key" -www -quiet >"$RUN/tls.log" 2>&1 </dev/null &
}

# True when this machine has a devvm install that the rig did not create.
real_install() {
  [ ! -e "$MARK" ] && { [ -e /usr/local/lib/devvm ] || [ -e /etc/devvm ] \
    || [ -e /etc/systemd/system/devvm-proxy.service ] \
    || nft list table inet devvm >/dev/null 2>&1; }
}

down() {
  if real_install; then
    echo "refusing: this machine has a devvm install the rig did not create; not touching it" >&2
    exit 1
  fi
  remove_origin
  if [ -f "$RUN/dnsmasq.pid" ]; then kill "$(cat "$RUN/dnsmasq.pid")" 2>/dev/null || true; fi
  if [ -f "$RUN/proxydns.pid" ]; then kill "$(cat "$RUN/proxydns.pid")" 2>/dev/null || true; fi
  if [ -e "$RUN/made-local" ]; then rm -f /etc/devvm/allowlist.local; fi
  systemctl disable --now devvm-proxy.service >/dev/null 2>&1 || true
  ip netns del "$NS" 2>/dev/null || true
  ip netns del "$NS2" 2>/dev/null || true
  ip link del "$DEVVM_NET" 2>/dev/null || true
  ip link del "$NET2" 2>/dev/null || true
  nft delete table bridge devvm 2>/dev/null || true
  nft delete table inet devvm 2>/dev/null || true
  rm -f /etc/devvm/firewall.nft /etc/systemd/system/devvm-proxy.service /etc/devvm/haproxy.cfg /etc/devvm/allowed-domains /etc/devvm/bogons
  rm -rf "$RUN" "/etc/netns/$NS" /usr/local/lib/devvm /run/devvm-proxy-applied /run/devvm-firewall-applied
  rmdir /etc/devvm 2>/dev/null || true      # kept if it holds allowlist.local
  systemctl daemon-reload
}

up() {
  local binary=${1:-}
  if [[ -z "$binary" || ! -x "$binary" ]]; then
    echo "pass the built devvm-host-network binary after 'up'" >&2; exit 1
  fi
  if real_install; then
    echo "refusing: this machine already has a devvm install (/usr/local/lib/devvm, /etc/devvm," >&2
    echo "devvm-proxy.service or the 'inet devvm' nft table). The rig would replace it." >&2
    exit 1
  fi
  install -d -o root -g root -m 0755 /usr/local/lib/devvm; touch "$MARK"
  mkdir -p "$RUN" "/etc/netns/$NS"
  # Bridge + "guest" namespace.
  if ! ip link show "$DEVVM_NET" >/dev/null 2>&1; then
    ip link add "$DEVVM_NET" type bridge
    ip addr add "$DEVVM_PROXY_IP/24" dev "$DEVVM_NET"
    ip link set "$DEVVM_NET" up
    # A private IPv6 address on the host, for the "name with only an IPv6
    # answer" test (see ssrf-v6.test below).
    ip -6 addr add "$RIG_V6/64" dev "$DEVVM_NET" nodad
    # A PUBLIC-range address held by the host, for the "name resolving to the
    # host's own public address" test. Local to this bridge; never routed.
    ip addr add "$RIG_HOSTPUB/32" dev "$DEVVM_NET"
  fi
  if ! ip netns list | grep -qw "$NS"; then
    ip netns add "$NS"
    ip link add rigveth0 type veth peer name rigveth1
    ip link set rigveth0 master "$DEVVM_NET" up
    ip link set rigveth1 netns "$NS"
    ip -n "$NS" addr add "$GUEST_IP/24" dev rigveth1
    ip -n "$NS" link set rigveth1 up
    ip -n "$NS" link set lo up
    ip -n "$NS" route add default via "$DEVVM_PROXY_IP"
  fi
  echo "nameserver $DEVVM_PROXY_IP" > "/etc/netns/$NS/resolv.conf"
  if ! ip link show "$NET2" >/dev/null 2>&1; then
    ip link add "$NET2" type bridge
    ip addr add "$GW2/24" dev "$NET2"
    ip link set "$NET2" up
  fi
  if ! ip netns list | grep -qw "$NS2"; then
    ip netns add "$NS2"
    ip link add rigveth2 type veth peer name rigveth3
    ip link set rigveth2 master "$NET2" up
    ip link set rigveth3 netns "$NS2"
    ip -n "$NS2" addr add "$GUEST2_IP/24" dev rigveth3
    ip -n "$NS2" link set rigveth3 up
    ip -n "$NS2" link set lo up
    ip -n "$NS2" route add default via "$GW2"
  fi

  # Install the egress files root-owned, exactly as on a real host.
  "$VM/host/install-egress.sh" --binary "$binary" >/dev/null

  install -d -o root -g root -m 0755 /etc/devvm
  if [ ! -e /etc/devvm/allowlist.local ]; then touch "$RUN/made-local"; fi
  if [ -e "$RUN/made-local" ]; then
    printf '%s\n' ssrf-loopback.test ssrf-bridge.test ssrf-metadata.test ssrf-v6.test ssrf-hostpub.test > /etc/devvm/allowlist.local
    chmod 0644 /etc/devvm/allowlist.local
  fi
  local guest_upstream="$UPSTREAM"
  local resolver_args=("--server=$UPSTREAM")
  if [[ ${RIG_FIXTURE:-0} == 1 ]]; then
    fixture_origin
    grep -qxF allowed.test /etc/devvm/allowlist.local || echo allowed.test >> /etc/devvm/allowlist.local
    guest_upstream=127.0.0.1#5399
    resolver_args=("--host-record=allowed.test,$origin_ip")
    if [[ ${RIG_LIVE:-0} == 1 ]]; then resolver_args+=("--server=$UPSTREAM"); fi
  fi

  # Allowlist-only DNS: the same lines the Incus driver puts in raw.dnsmasq.
  if [ -f "$RUN/dnsmasq.pid" ]; then kill "$(cat "$RUN/dnsmasq.pid")" 2>/dev/null || true; fi
  {
    echo "no-resolv"
    { cat /usr/local/lib/devvm/allowlist.conf; echo
      if [ -r /etc/devvm/allowlist.local ]; then cat /etc/devvm/allowlist.local; fi; } \
      | grep -vE '^[[:space:]]*#|^[[:space:]]*$' | sed 's/^cidr://' | LC_ALL=C sort -u \
      | while IFS= read -r d; do echo "server=/$d/$guest_upstream"; done
  } > "$RUN/dnsmasq.conf"
  dnsmasq --conf-file="$RUN/dnsmasq.conf" --pid-file="$RUN/dnsmasq.pid" \
    --interface="$DEVVM_NET" --bind-interfaces --except-interface=lo \
    --listen-address="$DEVVM_PROXY_IP" --no-hosts --no-dhcp-interface="$DEVVM_NET"

  # The proxy's resolver: a second dnsmasq that forwards everything upstream
  # but answers five test names with addresses the proxy must REFUSE to
  # connect to. They are put on the allowlist (below) so that the only thing
  # standing between the guest and those addresses is the proxy's bogon check.
  if [ -f "$RUN/proxydns.pid" ]; then kill "$(cat "$RUN/proxydns.pid")" 2>/dev/null || true; fi
  dnsmasq --pid-file="$RUN/proxydns.pid" --no-resolv --no-hosts "${resolver_args[@]}" \
    --listen-address=127.0.0.1 --port=5399 --bind-interfaces --cache-size=0 \
    --address=/ssrf-loopback.test/127.0.0.1 \
    --address=/ssrf-bridge.test/"$DEVVM_PROXY_IP" \
    --address=/ssrf-metadata.test/169.254.169.254 \
    --address=/ssrf-v6.test/"$RIG_V6" \
    --address=/ssrf-hostpub.test/"$RIG_HOSTPUB"


  DEVVM_PROXY_DNS=127.0.0.1:5399 /usr/local/lib/devvm/devvm-host-network apply
  echo "rig up: guest $GUEST_IP on $DEVVM_NET, DNS upstream $UPSTREAM"
}

case "${1:-}" in
  up)   up "${2:-}" ;;
  down) down ;;
  run)  shift; exec ip netns exec "$NS" "$@" ;;
  run2) shift; exec ip netns exec "$NS2" "$@" ;;
  *) echo "usage: $0 up BINARY | down | run CMD... | run2 CMD..." >&2; exit 1 ;;
esac
