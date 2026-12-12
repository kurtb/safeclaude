#!/usr/bin/env bash
# Called only from run.sh's private mounts with empty /run.
set -euo pipefail
vm=$1
bin=$2
[[ -f /run/test-rules && -f /run/test-systemctl ]] || exit 2
cli="$vm/devvm.sh"
cat > "$bin/incus" <<'INCUS'
#!/usr/bin/env bash
set -eu
printf '%s\n' "$*" >> /run/incus-calls
case "$1" in
  network)
    case "$2" in
      show) test -e "/run/$3" ;;
      create)
        touch "/run/$3"
        if [[ $3 == dvmp-* ]]; then
          echo "$3" > /run/net
          for option in "${@:4}"; do
            if [[ $option == user.devvm.owner=* ]]; then echo "${option#*=}" > /run/owner; fi
          done
        fi ;;
      set) : ;;
      get) cat /run/owner ;;
      delete) rm "/run/$3" ;;
      *) exit 2 ;;
    esac ;;
  info) test -e /run/name && { cat /run/state; } ;;
  init) echo "$3" > /run/name; echo 'Status: STOPPED' > /run/state ;;
  config) [[ $2 == device && $3 == get && $5 == eth0 && $6 == network ]] && cat /run/net ;;
  list)
    jq -n --arg name "$(cat /run/name)" --arg net "$(cat /run/net)" \
      --slurpfile extra /run/extra-device --slurpfile config /run/extra-config '
      [{ $name, profiles: ["default"],
         expanded_config: (if ($config[0] | type) == "object"
                           then {"limits.cpu": "4", "boot.autostart": "false"} + $config[0]
                           else $config[0] end),
         expanded_devices: ({eth0: {type: "nic", network: $net},
                             root: {type: "disk", path: "/", pool: "default"}} + $extra[0]) }
       | if $config[0] == "missing" then del(.expanded_config) else . end]' ;;
  start) echo 'Status: RUNNING' > /run/state ;;
  stop) echo 'Status: STOPPED' > /run/state ;;
  delete) rm /run/state ;;
  exec) [[ $* != *'id -u dev'* ]] ;;
  *) exit 2 ;;
esac
INCUS
cat > /usr/local/lib/devvm/host-egress.sh <<'EGRESS'
#!/bin/sh
echo 'apply installed egress' >> /run/incus-calls
test ! -f /run/fail-apply
EGRESS
cd /run
echo '{}' > extra-device
echo '{}' > extra-config
touch fail-apply
if "$cli" up --name driver; then echo "up ignored failed enforcement"; exit 1; fi
if grep -q '^start ' incus-calls; then exit 1; fi
grep -E '^network create dvmp-.*ipv4.nat=false ipv4.firewall=false ipv6.address=none dns.mode=none' incus-calls
grep -E '^init images:ubuntu/24.04/cloud .* --vm .*boot.autostart=false --network dvmp-' incus-calls
grep -Fx 'server=/installed-only.test/1.1.1.1' incus-calls
rm fail-apply
for device in disk nic; do
  jq -n --arg type "$device" '{inherited: {$type}}' > extra-device
  : > incus-calls
  if "$cli" up --name driver; then echo "accepted extra $device"; exit 1; fi
  if grep -q '^start ' incus-calls; then exit 1; fi
done
echo '{}' > extra-device
for key in raw.qemu raw.qemu.conf raw.qemu.scriptlet raw.apparmor; do
  jq -n --arg key "$key" '{($key): "inherited"}' > extra-config
  : > incus-calls
  if "$cli" up --name driver 2> up-error; then echo "accepted inherited $key"; exit 1; fi
  grep -F "$key" up-error
  if grep -q '^start ' incus-calls; then exit 1; fi
done
for config in null '"missing"'; do
  echo "$config" > extra-config
  : > incus-calls
  if "$cli" up --name driver 2> up-error; then echo "accepted unreadable expanded_config ($config)"; exit 1; fi
  grep -F 'Could not read the effective config' up-error
  if grep -q '^start ' incus-calls; then exit 1; fi
done
echo '{"user.note": "benign", "cloud-init.user-data": "#cloud-config", "security.secureboot": "true"}' > extra-config
: > incus-calls
"$cli" up --name driver
name=$(cat name)
awk '/^apply installed egress$/{apply=NR} /^start /{start=NR} END{exit !(apply && start>apply)}' incus-calls
"$cli" shell --name driver
"$cli" stop --name driver
"$cli" rm --name driver
grep -Fx "stop $name" incus-calls
grep -Fx "delete -f $name" incus-calls
[[ ! -f $(cat net) ]]

(
  source "$vm/lib/doctor.sh"
  report_proxy_usage devvmbr0 | grep -F 'legacy; quota shared by all VMs on this bridge'
  report_proxy_usage devvmbr0 | grep -F 'no stats socket'
  /usr/bin/python3 -c 'import socket; s = socket.socket(socket.AF_UNIX); s.bind("/run/devvm-proxy-applied/usage.sock")'
  incus() { return 1; }
  report_proxy_usage dvmp-1234abcd | grep -F 'could not read bridge IPv4 subnet'
  incus() { [[ "$*" = 'network get devvmbr0 ipv4.address' ]] && echo '10.63.0.1/24'; }
  sudo() {
    [[ "$*" = '-n /usr/bin/python3 -IB /usr/local/lib/devvm/lib/host-proxy-usage.py 10.63.0.1/24' ]] &&
      echo 'INFO  proxy connections in accepting worker: 0/256 active on 10.63.0.0/24'
  }
  report_proxy_usage devvmbr0 | grep -F '0/256 active on 10.63.0.0/24 for devvmbr0 (legacy;'
  sudo() { return 1; }
  report_proxy_usage devvmbr0 | grep -F '(legacy; quota shared by all VMs on this bridge) unavailable'
  rm /run/devvm-proxy-applied/usage.sock
)
