#!/usr/bin/env bash
# Exercise the installed CLI on a disposable, initialized Incus host.
# Container mode pre-creates a stopped instance on the driver's legacy bridge.
# This exercises normal migration and start without a container switch in devvm.
set -euo pipefail
mode=${1:-}
case "$#:$mode:${2:-}" in
  1:vm:|1:container:|2:vm:--test-clean) ;;
  *) echo "usage: incus-integration.sh vm [--test-clean] | container" >&2; exit 2 ;;
esac
case "$mode" in vm) test -c /dev/kvm ;; container) ;; *) exit 2 ;; esac
root=$(cd "$(dirname "$0")/.." && pwd)
project=$(mktemp -d)
cd "$project"
git init -q
git remote add origin https://github.com/kurtb/safeclaude.git
hash=$(printf '%s' "$(pwd -P)" | sha1sum)
slug=$(basename "$project" | LC_ALL=C tr '[:upper:]' '[:lower:]' | sed -E 's/[^a-z0-9]+/-/g; s/^-|-$//g')
name="devvm-$slug-${hash:0:8}"
net=dvmp-${name##*-}
if incus info "$name" &>/dev/null || incus network show "$net" &>/dev/null; then
  echo "Test project already exists" >&2; exit 1
fi
cleanup() {
  if [[ $? != 0 ]]; then incus info "$name" --show-log >&2 || true; fi
  devvm rm
  rm -rf "$project"
}
trap cleanup EXIT
export DEVVM_MEMORY=3GiB DEVVM_CPUS=2 DEVVM_DISK=10GiB
if [[ $mode == container ]]; then
  devvm allow --refresh
  incus init images:ubuntu/24.04/cloud "$name" --network devvmbr0 -c boot.autostart=false
  devvm up </dev/null
else
  DEVVM_CPUS=1 devvm up --cpus 2 --memory 3GiB --disk 10GiB </dev/null
fi
assert_guest_binary() {
  local host guest
  host=$(sha256sum /usr/local/lib/devvm/devvm)
  guest=$(incus exec "$name" -T -- sha256sum /usr/local/bin/devvm-guest)
  [[ ${host%% *} == "${guest%% *}" ]]
}
case "$mode" in
  vm) type=virtual-machine ;;
  container) type=container ;;
esac
incus list --format json | jq -e --arg n "$name" --arg t "$type" 'any(.[]; .name==$n and .type==$t and .status=="Running")'
[[ $(incus config device get "$name" eth0 network) == "$net" ]]
[[ $(incus network get "$net" ipv4.nat) == false ]]
stats=$(devvm stats)
if [[ $mode == vm ]]; then
  # Expect the 2 vCPUs and 3 GiB configured above, plus both host usage measurements.
  grep -Eq "^$name +Running +2 +3072\\.0 +[0-9]+\\.[0-9]{2} +[0-9]+\\.[0-9]$" <<<"$stats"
  grep -F 'Host usage (1/1 non-stopped VMs sampled)' <<<"$stats"
elif grep -Fq "$name" <<<"$stats"; then
  echo 'devvm stats included an Incus container' >&2; exit 1
fi
if [[ $mode == vm && ${2:-} == --test-clean && -f /etc/dnsmasq.d/devvm-ci ]]; then
  # Only the disposable workflow installs the standalone loopback fixture.
  # Its positive example.com answer must never reach the guest.
  (
    trap 'systemctl stop dnsmasq.service' EXIT
    systemctl start dnsmasq.service
    [[ $(dig @127.0.0.1 example.com A +short) == 192.0.2.42 ]]
    if devvm allow --refresh >blocked 2>&1; then exit 1; fi
    grep -E '^FAIL dnsmasq: .*ActiveState=active' blocked
    incus exec "$name" -T -- bash -se <<'GUEST'
getent ahostsv4 github.com
if getent ahostsv4 example.com; then echo "standalone DNS reached guest" >&2; exit 1; fi
GUEST
  )
  # A second resolver attempting to take the live project gateway must fail
  # specifically on bind. Check guest connectivity and denial again below.
  gateway=$(incus network get "$net" ipv4.address)
  if LC_ALL=C timeout 5 dnsmasq --keep-in-foreground --conf-file=/dev/null --bind-interfaces \
      --listen-address="${gateway%/*}" --pid-file= >conflict 2>&1; then
    exit 1
  fi
  cat conflict
  grep -Fq 'Address already in use' conflict
fi
incus exec "$name" -T -- bash -se <<'GUEST'
curl -fsSL --retry 3 --max-time 30 https://github.com/robots.txt >/dev/null
curl -fsSL --max-time 30 --resolve github.com:443:192.0.2.1 https://github.com/robots.txt >/dev/null
if getent ahostsv4 example.com; then echo "off-list DNS answered" >&2; exit 1; fi
if timeout 5 bash -c 'exec 3<>/dev/tcp/github.com/22'; then echo "SSH egress allowed" >&2; exit 1; fi
GUEST
if [[ $mode == vm ]]; then
  # Require two successful requests on the same guest TLS socket across a
  # host policy refresh. Disable automatic reconnects in the HTTP client.
  boot=$(incus exec "$name" -T -- cat /proc/sys/kernel/random/boot_id)
  coproc HTTPS { incus exec "$name" -T -- timeout 60 python3 -uc '
import http.client
client = http.client.HTTPSConnection("github.com", timeout=20)
client.connect()
client.auto_open = False
sock = client.sock
for attempt in range(2):
    if attempt and input() != "refreshed":
        raise SystemExit("missing refresh confirmation")
    client.request("HEAD", "/robots.txt")
    response = client.getresponse()
    response.read()
    if response.status != 200 or client.sock is not sock:
        raise SystemExit("lost guest HTTPS connection")
    if not attempt:
        print("connected")
client.close()
'; }
  https_pid=$!
  read -r status <&"${HTTPS[0]}"
  [[ $status == connected ]]
  devvm allow --refresh
  echo refreshed >&"${HTTPS[1]}"
  wait "$https_pid"
  [[ $(incus exec "$name" -T -- cat /proc/sys/kernel/random/boot_id) == "$boot" ]]
  echo "Guest boot and open HTTPS connection survived devvm allow --refresh"
  incus exec "$name" -- bash -c '! command -v docker >/dev/null'
  assert_setup_clean() {
    incus exec "$1" -T -- bash -ec '! compgen -G "/usr/local/lib/devvm-setup-*"'
  }
  incus exec "$name" -- test ! -e /usr/local/bin/devvm-guest
  devvm upgrade
  assert_guest_binary
  assert_setup_clean "$name"
  incus exec "$name" -- test -x /usr/local/bin/devvm-guest
  incus exec "$name" -- test -x /usr/local/bin/gh-auth-setup
  [[ $(incus exec "$name" -T -- readlink /usr/local/bin/gh-auth-setup) == /usr/local/bin/devvm-guest ]]
  devvm upgrade
  assert_guest_binary
  assert_setup_clean "$name"
  incus exec "$name" -T -- bash -se <<'GUEST'
# The bridge can cache answers, but a guest must not reuse a cached alias.
resolvectl query -t A download.docker.com
cache=$(resolvectl show-cache)
if grep -Fq 'download.docker.com' <<<"$cache"; then echo "guest DNS cached Docker records" >&2; exit 1; fi
if resolvectl query -t A example.com; then echo "off-list DNS answered after upgrade" >&2; exit 1; fi
if curl -fsS --max-time 5 --resolve example.com:443:192.0.2.1 https://example.com/; then echo "off-list TLS worked after upgrade" >&2; exit 1; fi
GUEST
  incus exec "$name" -- su - dev -c 'claude --version && docker version && docker buildx version && docker compose version'
  devvm up </dev/null
  incus exec "$name" -- test -d /home/dev/workspace/safeclaude/.git
  "$root/test/editor-test.sh" "$name"
  marker=/root/devvm-restore-test
  assert_restore_marker() {
    printf '%s\n' "$1" | incus exec "$name" -T -- cmp - "$marker"
  }
  write_restore_marker() {
    printf '%s\n' "$1" | incus exec "$name" -T -- tee "$marker" >/dev/null
    # A running disk-only snapshot cannot capture unflushed guest writes.
    incus exec "$name" -T -- sync -f "$marker"
    assert_restore_marker "$1"
  }
  write_restore_marker 'before snapshot'
  devvm snapshot restore-check
  write_restore_marker 'after snapshot'
  devvm restore restore-check
  assert_restore_marker 'before snapshot'
  [[ $(incus config device get "$name" eth0 network) == "$net" ]]
  incus exec "$name" -T -- rm "$marker"
  incus snapshot delete "$name" restore-check
  if devvm resize --cpus 1 >"$project/resize.log" 2>&1; then exit 1; fi
  grep -F 'devvm stop' "$project/resize.log"
  devvm stop
  if devvm up --cpus 1 </dev/null >"$project/resize.log" 2>&1; then exit 1; fi
  grep -F 'devvm resize' "$project/resize.log"
  if devvm resize --cpus 1 --disk 9GiB >"$project/resize.log" 2>&1; then exit 1; fi
  grep -F 'cannot shrink' "$project/resize.log"
  [[ $(incus config get "$name" limits.cpu) == 2 ]]
  devvm snapshot before-growth
  devvm resize --cpus 1 --memory 2560MiB --disk 11GiB
  [[ $(incus config get "$name" limits.cpu) == 1 ]]
  [[ $(incus config get "$name" limits.memory) == 2560MiB ]]
  [[ $(incus config device get "$name" root size) == 11GiB ]]
  # A disk-only restore can leave a 10 GiB disk under an 11 GiB quota.
  devvm restore before-growth
  devvm resize --disk 11GiB
  incus snapshot delete "$name" before-growth
  devvm resize --memory 3GiB
  devvm up </dev/null
  [[ $(incus exec "$name" -T -- nproc) == 1 ]]
  [[ $(incus config get "$name" limits.memory) == 3GiB ]]
  incus exec "$name" -T -- lsblk -bdno SIZE | grep -Fx 11811160064
  if [[ ${DEVVM_TEST_GUEST_TOOLS:-0} == 1 ]]; then
    "$root/test/guest-tools-live.sh" "$name"
  fi
fi
if [[ $mode == vm && ${2:-} == --test-clean ]]; then
  # Exercise bulk deletion only on a disposable runner with exactly our resources.
  devvm snapshot before-clean
  preview=$(devvm clean)
  targets=$(awk '/^  (VM|bridge) /' <<<"$preview")
  [[ $targets == "$(printf '  VM %s (including all snapshots)\n  bridge %s' "$name" "$net")" ]] || {
    echo "Unexpected cleanup preview; leaving all resources in place:" >&2
    echo "$preview" >&2; exit 1
  }
  devvm clean --yes
  devvm clean --yes | grep -F 'No SafeClaude resources to remove.'
else
  devvm stop
  devvm rm
fi
if incus info "$name" &>/dev/null || incus network show "$net" &>/dev/null; then
  echo "Project resources survived removal" >&2; exit 1
fi
if [[ $mode == vm ]]; then
  alias=safeclaude-base-ubuntu-24.04-v1
  prepared_fingerprint() {
    incus image list "$alias" --format json | jq -er --arg alias "$alias" '
      .[] | select(any(.aliases[]?; .name == $alias) and .public == false) | .fingerprint'
  }
  devvm rebuild-image
  previous=$(prepared_fingerprint)
  devvm rebuild-image
  base=$(prepared_fingerprint)
  [[ $previous != "$base" ]]
  incus image info "$previous" >/dev/null
  [[ -z $(incus list '^dvmbase-build-' --format csv -c n) ]]
  incus network list --format json | jq -e '
    all(.[]; (.config["user.devvm.owner"] // "" | startswith("dvmbase-build-")) | not)'
  git remote remove origin
  # Measure consecutive fresh instances on the same runner, pool and image.
  for clone in {1..5}; do
    (
      label="$name-$clone"
      hash=$(printf '%s' "name:$label" | sha1sum)
      guest="devvm-$label-${hash:0:8}"
      trap 'devvm rm --name "$label"' EXIT
      SECONDS=0
      devvm up --name "$label" </dev/null
      [[ $(incus config get "$guest" volatile.base_image) == "$base" ]]
      [[ $(incus config device get "$guest" eth0 network) == "dvmp-${guest##*-}" ]]
      incus exec "$guest" -T -- timeout 60 bash -se >"$project/$clone.ids" <<'GUEST'
if compgen -G "/usr/local/lib/devvm-setup-*"; then exit 1; fi
su - dev -c 'git --version && gh --version && claude --version' >&2
test -z "$(ls -A /home/dev/workspace)"
test ! -e /home/dev/.config/gh/hosts.yml
test ! -e /home/dev/.claude/.credentials.json
test ! -e /etc/ssh/devvm_authorized_keys
test ! -e /root/.bash_history
test ! -e /home/dev/.bash_history
cat /etc/machine-id
ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub | awk '{print $2}'
sha256sum /run/incus_agent/agent.crt | cut -d' ' -f1
while ! docker info --format '{{.ID}}' 2>/dev/null; do sleep 1; done
GUEST
      echo "Prepared $clone project VM usable in $SECONDS seconds (no repository clone)."
    )
  done
  paste "$project"/{1..5}.ids |
    awk 'NF != 5 { bad=1 } { for (i=1; i<=NF; i++) if (seen[NR, $i]++) bad=1 } END { exit (bad || NR != 4) }'
fi
# The stock nftables.service flushes the whole ruleset on each of these.
# Its devvm drop-in must put the same guest firewall back every time.
for family in inet bridge; do nft -s list table "$family" devvm >"$project/fw-$family"; done
for action in restart reload stop; do
  systemctl "$action" nftables.service
  for family in inet bridge; do
    nft -s list table "$family" devvm | cmp - "$project/fw-$family" || {
      echo "$family devvm table not restored after nftables $action" >&2; exit 1; }
  done
done
trap - EXIT
rm -rf "$project"
