#!/usr/bin/env bash
# Static checks and offline tests of the CLI, DNS config and proxy policy.
set -euo pipefail
root=$(cd "$(dirname "$0")/.." && pwd)
case "$#:${1-}" in 0:|1:--rig) ;; *) echo "usage: $0 [--rig]" >&2; exit 2 ;; esac
while IFS= read -r -d '' script; do
  case $(head -c 120 "$script" | head -n1) in
    '#!'*bash*|'#!'*'/sh') shellcheck --severity=warning "$script" ;;
  esac
done < <(find "$root" -name .git -prune -o -type f -print0)
command -v go >/dev/null || { echo "Install the Go version in go.mod to run the tests" >&2; exit 1; }
GOTOOLCHAIN=local GOWORK=off go test -C "$root" -mod=readonly ./test/release-scan
"/usr/bin/python3" -B "$root/test/install-host-test.py"
GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 go test -C "$root" -mod=readonly -timeout=60s -count=1 ./cmd/devvm ./internal/preflight ./internal/hostnet ./internal/guestdoctor ./internal/operator ./internal/inventory

LC_ALL=C awk -F. '
  /^[[:space:]]*(#|$)/ { next }
  { for (i=1; i<=NF; i++) if (length($i)>63) {print FILENAME ":" FNR ": label too long"; bad=1} }
  !/^([a-z0-9]([a-z0-9-]*[a-z0-9])?\.)+[a-z][a-z0-9-]*[a-z0-9]$/ || seen[$0]++ {
    printf "%s:%d: invalid or duplicate hostname: %s\n", FILENAME, FNR, $0; bad=1
  }
  END { if (!length(seen)) bad=1; exit bad }
' "$root/vm/allowlist.conf"

# Keep absolute install paths inside private mounts, and prevent network
# access even if a stub is missing. No host service or firewall is changed.
if [[ $EUID != 0 ]] && ! sudo -n true 2>/dev/null; then
  [[ ${1-} != --rig ]] || { echo "--rig requires root" >&2; exit 1; }
  echo "Static checks passed. SKIP namespace tests (run sudo test/run.sh)."
  exit 0
fi
runtime=$(mktemp -d)
trap 'rm -rf -- "$runtime"' EXIT
(
  cd "$root"
  export GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0
  go test -c -mod=readonly -o "$runtime/operator.test" ./internal/operator
  go build -mod=readonly -o "$runtime/devvm" ./cmd/devvm
  cp "$runtime/devvm" "$runtime/devvm-guest"
)
bash "$root/ci/test-devvm-cli.sh" "$runtime/devvm" "$runtime/devvm-guest"
sudo unshare --mount --net --propagation private bash -eu -o pipefail -s "$root" "$runtime/devvm" <<'ISOLATED'
root=$1 cli=$2
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT
cp -L /etc/{passwd,group} "$scratch"
awk_bin=$(readlink -f "$(command -v awk)")
nft_bin=$(command -v nft)
for path in /usr/local/lib /etc /run; do mount -t tmpfs tmpfs "$path"; done
cp "$scratch"/{passwd,group} /etc
# HAProxy 2.4 connects a UDP socket even during config validation.
ip link set lo up
echo 'nameserver 127.0.0.1' > /etc/resolv.conf
mkdir -p /etc/systemd/system /usr/local/lib/devvm "$scratch/bin"
mkdir -m 0750 /usr/local/lib/devvm/sizing.lock
network=/usr/local/lib/devvm/devvm-host-network
install -m 0755 "$cli" "$network"
for alias in host-egress.sh host-firewall.sh; do
  install -m 0755 "$cli" "/usr/local/lib/devvm/$alias"
done
install -m 0644 "$root/vm"/allowlist.conf "$root/vm"/proxy/{haproxy.cfg,bogons.lst} /usr/local/lib/devvm/
install -m 0644 "$root/vm"/proxy/devvm-proxy.service /etc/systemd/system/
export PATH="$scratch/bin:$PATH"
# The privileged DNS helper always reads the root-owned installation.
DEVVM_INSTALL_DIR="$scratch" "$network" dns 1.1.1.1 > /run/installed-dns
grep -Fxq 'server=/github.com/1.1.1.1' /run/installed-dns
# The mount hides /etc/alternatives/awk on hosts that use it.
ln -s "$awk_bin" "$scratch/bin/awk"
"$root/test/release-install-test.sh" "$cli"
cat >"$scratch/bin/incus" <<'INCUS'
#!/bin/sh
case "$1 $2" in
  'network show') exit 0 ;;
  'network list') echo '[]' ;;
  'network set') printf '%s\n' "$4" > /run/test-dns ;;
  *) echo "unexpected incus invocation: $*" >&2; exit 1 ;;
esac
INCUS
cat >"$scratch/bin/nft" <<'NFT'
#!/bin/sh
case "$1" in
  -f) test ! -e /run/test-nft-fail && cp "$2" /run/test-rules ;;
  -s) echo "test readback of $*" ;;
  *) exit 1 ;;
esac
NFT
printf '#!/bin/sh\nprintf "%%s\\n" "$*" >>/run/test-systemctl\n' >"$scratch/bin/systemctl"
printf '#!/bin/sh\nexec "$@"\n' >"$scratch/bin/sudo"
chmod +x "$scratch/bin/"*

extra=/etc/devvm/allowlist.local
live=/etc/devvm/allowed-domains
host=vm-ci.example
# Exercise a non-/24 project in this private network namespace.
ip netns add source-test
trap 'ip netns del source-test; rm -rf "$scratch"' EXIT
ip link add dvmp-1234abcd type veth peer name client netns source-test
ip addr add 192.0.2.65/27 dev dvmp-1234abcd
ip link set dvmp-1234abcd up
# Keep automatic IPv6 neighbor discovery out of the drop counter.
if [[ -e /proc/sys/net/ipv6 ]]; then
  ip netns exec source-test sysctl -qw net.ipv6.conf.client.disable_ipv6=1
fi
ip -n source-test link set client up
/usr/local/lib/devvm/host-egress.sh
for alias in host-egress.sh host-firewall.sh; do
  status=0
  "/usr/local/lib/devvm/$alias" apply 2>/run/alias-error || status=$?
  [[ $status == 2 ]]
  grep -Fq 'usage: devvm-host-network' /run/alias-error
done
"$cli" allow "https://VM-CI.EXAMPLE/path"
[[ $(stat -c '%u:%g:%a' "$extra") == 0:0:644 ]]
grep -Fx "$host" "$extra" >/dev/null
grep -Fx "$host" "$live" >/dev/null
grep -Fx "server=/$host/1.1.1.1" /run/test-dns >/dev/null
grep -F 'table inet devvm' /run/test-rules >/dev/null
cp /run/test-rules /run/first-policy
rm /run/test-rules
chown 65534:65534 /etc/devvm/firewall.nft
if "$network" firewall --restore >/run/restore-error 2>&1; then
  echo 'firewall restore accepted a non-root-owned policy' >&2
  exit 1
fi
grep -Fq 'firewall.nft must be root-owned' /run/restore-error
test ! -e /run/test-rules
chown 0:0 /etc/devvm/firewall.nft
"$network" firewall --restore
cmp /run/first-policy /run/test-rules
rm /run/test-rules
# Units loaded before daemon-reload still use the old path.
/usr/local/lib/devvm/host-firewall.sh --restore
cmp /run/first-policy /run/test-rules
grep -Fx 'test readback of -s list table bridge devvm' /run/devvm-firewall-applied/bridge
"$nft_bin" -f /run/test-rules
"$nft_bin" -s list chain inet devvm input | grep -F 'iifname "lo" return'
# The kernel normalizes the gateway to the network prefix. Both bridge types
# must reach the default-deny source check before conntrack or redirects.
grep -F 'iifname "devvmbr0" jump guest_source' /run/test-rules
grep -F 'iifname "dvmp-*" jump guest_source' /run/test-rules
"$nft_bin" -s list chain inet devvm antispoof | grep -F 'hook prerouting priority raw'
"$nft_bin" -s list chain inet devvm guest_source > /run/test-sources
grep -F 'fib saddr . iif oif missing counter drop' /run/test-sources
grep -F 'iifname "devvmbr0" ip saddr 10.63.0.0/24 return' /run/test-sources
grep -F 'iifname "dvmp-1234abcd" ip saddr 192.0.2.64/27 return' /run/test-sources
grep -Ex '[[:space:]]+counter drop' /run/test-sources
# The isolated peer has a real return route but lies outside the /27. Its
# ordinary DNS datagram must hit the final subnet drop, even with that route.
ip -n source-test addr add 192.0.2.98/26 dev client
ip route add 192.0.2.98/32 dev dvmp-1234abcd
ip netns exec source-test bash -c 'echo test > /dev/udp/192.0.2.65/53'
"$nft_bin" list chain inet devvm guest_source | grep -E '^[[:space:]]+counter packets [1-9][0-9]* bytes [0-9]+ drop'
# Rename the peer outside dvmp-* to model a LAN interface. Verify the kernel
# drops traffic for both listeners at the proxy address.
ip link set dvmp-1234abcd down
ip link set dvmp-1234abcd name test-lan
ip link set test-lan up
ip route replace 192.0.2.98/32 dev test-lan
ip addr add 10.63.0.1/32 dev test-lan
ip -n source-test route add 10.63.0.1/32 via 192.0.2.65
for port in 3129 3130; do
  "$nft_bin" -f /run/test-rules
  if ip netns exec source-test timeout 1 bash -c 'exec 3<>/dev/tcp/10.63.0.1/"$1"' _ "$port"; then exit 1; fi
  "$nft_bin" list chain inet devvm input | grep -E 'ip daddr 10\.63\.0\.1 tcp dport .*counter packets [1-9][0-9]* bytes [0-9]+ drop'
done
for gateway in 10.63.0.1 192.0.2.65; do
  ip netns exec source-test bash -c 'echo test > /dev/udp/"$1"/53' _ "$gateway"
  "$nft_bin" list chain inet devvm input | grep -F "ip daddr $gateway " | grep -E 'dport 53 counter packets [1-9][0-9]* bytes [0-9]+ drop'
done
ip netns del source-test
trap 'rm -rf "$scratch"' EXIT
grep -Fx 'restart devvm-proxy.service' /run/test-systemctl >/dev/null
"$cli" allow "$host"
[[ $(grep -Fxc "$host" "$extra") == 1 ]]
if "$cli" allow '*.invalid'; then echo "accepted a wildcard" >&2; exit 1; fi
"$cli" allow | grep -F "$host"
if "$cli" allow --refresh "$host"; then exit 1; fi
grep -Fx "$host" "$extra"
for bad in '192.0.2.1' 'bad.test # comment' 'bad;host.test' 'host.test:443'; do
  if "$cli" allow "$bad"; then exit 1; fi
done
base=/usr/local/lib/devvm/allowlist.conf
echo installed-only.test >> "$base"
"$cli" allow | grep -Fx '  installed-only.test'
"$cli" allow installed-only.test | grep -F 'already allowed: installed-only.test'
"$cli" allow --rm installed-only.test 2>&1 | grep -F 'is on the base list'
if grep -Fx installed-only.test "$extra"; then exit 1; fi
"$cli" allow cidr:legacy.test > /run/output 2>&1
grep -F 'no longer needed' /run/output
grep -Fx legacy.test "$extra"
cp "$base" /run/base
echo 'not a hostname' >> "$base"
if "$cli" allow retry.test >/run/output 2>&1; then exit 1; fi
grep -F 'NOT fully applied' /run/output
mv /run/base "$base"
"$cli" allow retry.test
grep -Fxc 'server=/retry.test/1.1.1.1' /run/test-dns | grep -Fx 1
: >/run/test-systemctl
applied=/run/devvm-proxy-applied/allowed-domains
cp "$applied" /run/previously-applied
cp /etc/devvm/firewall.nft /run/previous-firewall
touch /run/test-nft-fail
if "$cli" allow --rm "$host" >/run/error 2>&1; then exit 1; fi
grep -F 'load firewall policy' /run/error
if grep -F "$host" "$extra" "$live" /run/test-dns; then exit 1; fi
grep -Fx "$host" "$applied"
cmp /run/previously-applied "$applied"
cmp /run/previous-firewall /etc/devvm/firewall.nft
test ! -s /run/test-systemctl
rm /run/test-nft-fail
"$cli" allow --refresh
grep -Fx 'restart devvm-proxy.service' /run/test-systemctl >/dev/null
cmp "$applied" "$live"
cp "$live" /run/good-domains
cp /etc/devvm/haproxy.cfg /run/good-proxy
cp "$base" /run/good-base
cp /run/test-dns /run/good-dns
dns_must_fail() {
  if "$cli" allow --refresh >/run/error 2>&1; then exit 1; fi
  grep -F "$1" /run/error
  cmp /run/good-dns /run/test-dns
  cmp /run/good-domains "$live"
}
mv "$base" /run/missing-base
dns_must_fail 'install-host.sh'
mv /run/missing-base "$base"
chmod 0666 /usr/local/lib/devvm/allowlist.conf
dns_must_fail 'install-host.sh'
chmod 0644 /usr/local/lib/devvm/allowlist.conf
DEVVM_DNS_UPSTREAM=256.0.0.1 dns_must_fail 'UPSTREAM'
for list in "$base" "$extra"; do
  cp "$list" /run/original-list
  echo 'example.com/#' >> "$list"
  dns_must_fail 'not a plain host name'
  mv /run/original-list "$list"
done
printf '  cidr:MiXeD.test  \r\nmixed.test\n' >> "$extra"
"$cli" allow --refresh
grep -Fxc 'server=/mixed.test/1.1.1.1' /run/test-dns | grep -Fx 1
sed -n 's|^server=/\([^/]*\)/.*|\1|p' /run/test-dns | cmp - "$live"
cp "$live" /run/good-domains
apply_must_fail() {
  if "$network" apply > /run/error 2>&1; then exit 1; fi
  grep -Fi "$1" /run/error
  cmp /run/good-domains "$live"
  cmp /run/good-proxy /etc/devvm/haproxy.cfg
}
chown 65534 "$base"
apply_must_fail 'must be root-owned'
chown 0 "$base"
echo 'host.test # invalid' >> "$base"
apply_must_fail 'not a plain host name'
mv "$extra" /run/extras
: > "$base"
apply_must_fail 'allowlist is empty'
mv /run/extras "$extra"
mv /run/good-base "$base"
echo invalid-directive >> /usr/local/lib/devvm/haproxy.cfg
apply_must_fail 'generated proxy config is invalid'
install -m 0755 "$root/test/testdata/incus" "$scratch/bin/incus"
# Both the legacy wrapper and direct invocation reach this installed command.
cat > /usr/local/lib/devvm/devvm-host-network <<'EGRESS'
#!/bin/sh
[ "$#" = 1 ] && [ "$1" = apply ] || exit 2
echo 'apply installed egress' >> /run/incus-calls
test ! -f /run/fail-apply
EGRESS
DEVVM_TEST_CLI="$cli" "${cli%/*}/operator.test" -test.run '^TestDriverNamespace$' -test.timeout 2m
ISOLATED
if [[ ${1-} == --rig ]]; then
  sudo "$root/test/egress-test.sh" --down "$runtime/devvm"
else
  echo "SKIP systemd egress rig (run with --rig on a disposable host)"
fi
echo "VM checks passed."
