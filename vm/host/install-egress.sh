#!/usr/bin/env bash
# Install the host-side egress enforcement root-owned, so a user/agent that can
# write the checkout can NOT alter what runs as root.
# Shared by install-host.sh and the Incus-free egress test rig.
set -euo pipefail
SRC="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
DEST=/usr/local/lib/devvm

[ "$(id -u)" = 0 ] || { echo "run as root: sudo $0" >&2; exit 1; }
binary=
case "$#:${1-}" in
  2:--binary) binary=$2 ;;
  0:)
    if [[ -f "$SRC/.release-bundle" ]]; then
      arch=$(dpkg --print-architecture)
      case "$arch" in amd64|arm64) ;; *) echo "unsupported release architecture: $arch" >&2; exit 1 ;; esac
      binary="$SRC/bin/linux-$arch/devvm-host-network"
    fi ;;
  *) echo "usage: $0 [--binary PATH]" >&2; exit 2 ;;
esac
if [[ -n "$binary" && ( ! -f "$binary" || ! -x "$binary" ) ]]; then
  echo "missing network helper: $binary" >&2; exit 1
fi
command -v haproxy >/dev/null \
  || { echo "haproxy is not installed. Install it first:  apt install haproxy" >&2; exit 1; }
# The proxy config uses do-resolve and address matching on variables.
hv="$(haproxy -v | sed -n '1s/^HAProxy version \([0-9]*\)\.\([0-9]*\).*/\1 \2/p')"
read -r hmaj hmin <<<"${hv:-0 0}"
# 2.8 (Ubuntu 24.04) is the oldest version this has been tested on.
{ [ "$hmaj" -gt 2 ] || { [ "$hmaj" -eq 2 ] && [ "$hmin" -ge 8 ]; }; } \
  || { echo "haproxy 2.8 or newer is required (found: $(haproxy -v | head -1))" >&2; exit 1; }

install -d -o root -g root -m 0755 "$DEST"
if [[ -n "$binary" ]]; then
  candidate=$(mktemp "$DEST/.devvm-host-network.XXXXXX")
  trap 'rm -f "$candidate"' EXIT
  install -T -o root -g root -m 0755 "$binary" "$candidate"
  mv -fT "$candidate" "$DEST/devvm-host-network"
  scripts="$SRC/host"
else
  scripts="$SRC/lib"
fi
# Preserve the installed paths used by systemd and the Incus driver.
install -o root -g root -m 0755 "$scripts"/host-{firewall,egress}.sh "$DEST/"
if [[ -z "$binary" ]]; then rm -f "$DEST/devvm-host-network"; fi
install -o root -g root -m 0644 "$SRC/allowlist.py" "$DEST/allowlist.py"
install -o root -g root -m 0644 "$SRC/allowlist.conf"       "$DEST/allowlist.conf"
install -o root -g root -m 0644 "$SRC/proxy/haproxy.cfg"    "$DEST/haproxy.cfg"
install -o root -g root -m 0644 "$SRC/proxy/bogons.lst"     "$DEST/bogons.lst"
# Files from the Squid-based design, no longer used.
rm -f "$DEST/squid.conf" "$DEST/resolve-allowlist.sh"
# Upgrade from the Squid-based design: remove its drop-in so Squid releases the
# ports the new proxy binds. Squid itself is no longer used by devvm.
if [ -e /etc/squid/conf.d/devvm.conf ]; then
  rm -f /etc/squid/conf.d/devvm.conf /etc/squid/devvm-allowed-domains /etc/squid/devvm-proxy.pem
  if systemctl is-active --quiet squid; then
    systemctl restart squid \
      || echo "WARNING: squid did not restart cleanly; stop it (systemctl stop squid) before the next 'devvm up'" >&2
  fi
  echo "Removed the old Squid drop-in. squid is no longer used by devvm (apt remove squid-openssl if nothing else needs it)."
fi

# The dedicated proxy instance. host-egress.sh writes its config and starts it;
# it is not started here because the bridge it binds to may not exist yet.
unit=/etc/systemd/system/devvm-proxy.service
unit_changed=1; cmp -s "$SRC/proxy/devvm-proxy.service" "$unit" && unit_changed=0
install -o root -g root -m 0644 "$SRC/proxy/devvm-proxy.service" "$unit"
systemctl daemon-reload
# A running proxy keeps its old unit settings until restarted.
if [ "$unit_changed" = 1 ]; then systemctl try-restart devvm-proxy.service || true; fi

echo "Installed to $DEST (root-owned). The driver runs $DEST/host-egress.sh via sudo."
echo "Requires haproxy and nftables. Incus serves DNS using dnsmasq-base."
echo "Keep any standalone dnsmasq.service inactive and disabled or masked."
echo "devvm runs its own HAProxy instance through devvm-proxy.service."
