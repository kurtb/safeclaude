#!/usr/bin/env bash
# Restore the last complete policy before Incus starts, even when its bridges
# do not exist yet. nft's interface-name matches do not need kernel ifindices.
set -euo pipefail
NET="${DEVVM_NET:-devvmbr0}"
SUBNET="${DEVVM_SUBNET:-10.63.0.0/24}"
PROXY_IP="${DEVVM_PROXY_IP:-10.63.0.1}"
state=/etc/devvm/firewall.nft

# Keep the kernel's normalized rules (without counters) for devvm doctor.
snapshot() {
  local dir=/run/devvm-firewall-applied family
  install -d -o root -g root -m 0755 "$dir"
  for family in inet bridge; do
    nft -s list table "$family" devvm >"$dir/$family.new"
    mv -f "$dir/$family.new" "$dir/$family"
  done
}

exec 8>/run/devvm-firewall.lock
flock -w 120 8
if [[ ${1:-} == --restore && -f $state ]]; then
  nft -f "$state"
  snapshot
  exit 0
fi

install -d -o root -g root -m 0755 /etc/devvm
rules=$(mktemp /etc/devvm/.firewall.XXXXXX)
trap 'rm -f "$rules"' EXIT
# The coordinator bridge retains the proxy address used by older releases.
# Each project bridge has its own Incus DHCP/DNS server. Permit DNS only to
# that particular gateway. A newly created bridge matches the default deny
# immediately and gets its DNS rule on the next apply, before starting a VM.
bridges=$(ip -j -4 addr show | jq -r '
  .[] | select(.ifname // "" | test("^dvmp-[a-f0-9]{8}$")) |
  .ifname as $bridge | .addr_info[] | select(.family == "inet" and .scope == "global") |
  "\($bridge) \(.local) \(.prefixlen)"')
{
  cat <<NFT
add table inet devvm
delete table inet devvm
table inet devvm {
  # Check the source before conntrack, DNS, proxy redirects and forwarding.
  # A valid route alone could include another subnet. The prefix alone could
  # include an address routed elsewhere. Require both for guest IPv4, except
  # initial DHCP broadcasts. IPv6 reaches the final drop.
  chain antispoof {
    type filter hook prerouting priority raw; policy accept;
    iifname "$NET" jump guest_source
    iifname "dvmp-*" jump guest_source
  }
  chain guest_source {
    ip saddr 0.0.0.0 ip daddr 255.255.255.255 udp sport 68 udp dport 67 return
    meta nfproto ipv4 fib saddr . iif oif missing counter drop
    iifname "$NET" ip saddr $SUBNET return
NFT
  # nft masks off the host bits of each gateway/prefix pair. A project with
  # no global IPv4 address hits the final drop until the next refresh.
  while read -r bridge gateway prefix; do
    [[ -n $bridge ]] || continue
    printf '    iifname "%s" ip saddr %s/%s return\n' "$bridge" "$gateway" "$prefix"
  done <<< "$bridges"
  cat <<NFT
    counter drop
  }
  chain prerouting {
    type nat hook prerouting priority dstnat;
    iifname "$NET" ip saddr $SUBNET tcp dport 80 dnat ip to $PROXY_IP:3129
    iifname "$NET" ip saddr $SUBNET tcp dport 443 dnat ip to $PROXY_IP:3130
    iifname "dvmp-*" tcp dport 80 dnat ip to $PROXY_IP:3129
    iifname "dvmp-*" tcp dport 443 dnat ip to $PROXY_IP:3130
  }
  chain input {
    type filter hook input priority filter; policy accept;
    iifname "$NET" jump guest
    iifname "dvmp-*" jump guest
    iifname "lo" return
    # The guest chain accepts redirected web traffic. Keep the listeners
    # private even on hosts that route the coordinator address from the LAN.
    ip daddr $PROXY_IP tcp dport { 3129, 3130 } counter drop
    ip daddr $PROXY_IP meta l4proto { tcp, udp } th dport 53 counter drop
NFT
  while read -r bridge gateway _; do
    [[ -n $bridge ]] || continue
    printf '    ip daddr %s meta l4proto { tcp, udp } th dport 53 counter drop\n' "$gateway"
  done <<< "$bridges"
  cat <<NFT
  }
  chain guest {
    ct state established,related accept
    udp dport 67 accept
    iifname "$NET" ip daddr $PROXY_IP udp dport 53 accept
    iifname "$NET" ip daddr $PROXY_IP tcp dport 53 accept
NFT
  while read -r bridge gateway _; do
    [[ -n $bridge ]] || continue
    printf '    iifname "%s" ip daddr %s udp dport 53 accept\n' "$bridge" "$gateway"
    printf '    iifname "%s" ip daddr %s tcp dport 53 accept\n' "$bridge" "$gateway"
  done <<< "$bridges"
  cat <<NFT
    ip daddr $PROXY_IP ct status dnat tcp dport { 3129, 3130 } accept
    counter drop
  }
  chain forward {
    type filter hook forward priority filter; policy accept;
    iifname "$NET" counter reject
    iifname "dvmp-*" counter reject
    oifname "$NET" drop
    oifname "dvmp-*" drop
  }
}
# Protect existing guests on the legacy shared segment during migration.
add table bridge devvm
delete table bridge devvm
table bridge devvm {
  chain forward {
    type filter hook forward priority filter; policy accept;
    meta ibrname "$NET" drop
    meta ibrname "dvmp-*" drop
  }
}
NFT
} >"$rules"
nft -f "$rules"
mv -f "$rules" "$state"
snapshot
