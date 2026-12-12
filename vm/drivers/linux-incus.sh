#!/usr/bin/env bash
# Linux driver: Incus VM, CLONE-ONLY, host-enforced egress via a by-name proxy
# (lib/host-egress.sh + proxy/haproxy.cfg) + allowlist-only DNS (Incus's own dnsmasq,
# made allowlist-only here via the network's raw.dnsmasq).
#
# Strongest of the OS drivers. No host filesystem is mounted (clone-only), and
# all egress is enforced host-side where guest-root can't reach it. Edit the
# in-VM clone via devvm shell, SSH over Incus, or explicit file copies.
# New VMs use a prepared local base image when available, otherwise boot bare.
#
# Verbs (from ../devvm.sh):  ensure <name> <repo> <vmdir> | shell | stop | rm
#                            | refresh (re-apply the allowlist; no VM touched)
#
# STATUS: validated live on ARM Incus 7.5.1 + KVM (create, boot, clone, egress
# smoke test). Spots still needing a live check are marked VERIFY.
set -euo pipefail
verb="${1:?}"; name="${2:?}"; repo="${3:-}"; VMDIR="${4:?}"
IMAGE="images:ubuntu/24.04/cloud"
BASE_ALIAS="safeclaude-base-ubuntu-24.04-v1"
BASE_DISK="10GiB"
NET="devvmbr0"
prepared_image=""

need() { command -v incus >/dev/null || { echo "incus not installed" >&2; exit 1; }; }

# Build allowlist-only DNS config for Incus's OWN dnsmasq (it owns :53 on the
# bridge and serves DHCP — a second dnsmasq can't bind the port; confirmed on a
# live host). `no-resolv` kills the default upstream; one server=/<domain>/<up>
# per allowlisted host means only allowlisted zones resolve — everything else
# gets no upstream => NXDOMAIN. Sourced from the installed root-owned allowlist
# so DNS shares one list with the proxy. Validate before changing a bridge.
build_raw_dnsmasq() {
  local extra=/etc/devvm/allowlist.local parser=/usr/local/lib/devvm/allowlist.py
  local lists=(/usr/local/lib/devvm/allowlist.conf) run=()
  if [[ ! -f $parser || $(stat -c '%u:%a' "$parser") != 0:644 || ! -f ${lists[0]} ]]; then
    echo "Missing or unsafe installed allowlist files. Run sudo ./vm/install-host.sh from a trusted checkout." >&2
    return 1
  fi
  if [[ -e $extra ]]; then
    lists+=("$extra")
    # A root-only extras file still belongs in both policies. Only run the
    # installed parser with privilege, never code from a checkout.
    if [[ ! -r $extra ]]; then run=(sudo); fi
  fi
  "${run[@]}" /usr/bin/python3 -IB "$parser" \
    --dns "${DEVVM_DNS_UPSTREAM:-1.1.1.1}" "${lists[@]}"
}

check_host_dnsmasq() {
  /usr/bin/python3 -IB "$VMDIR/host/check-packages.py" --dnsmasq-only
}

ensure_network() {
  check_host_dnsmasq
  local raw
  raw="$(build_raw_dnsmasq)" || return 1
  if ! incus network show "$NET" >/dev/null 2>&1; then
    # Dedicated bridge; Incus firewalling OFF (our nftables own egress), nat=false
    # (the proxy originates on the host, so the guest needs no NAT — a forward-chain
    # hole isn't real egress), dns.mode=none (no auto instance DNS records; the
    # DNS *content* comes from raw.dnsmasq, set just below).
    # VERIFY subnet matches DEVVM_SUBNET in host-egress.sh (10.63.0.0/24).
    incus network create "$NET" \
      ipv4.address=10.63.0.1/24 ipv4.nat=false ipv4.firewall=false \
      dns.mode=none ipv6.address=none
  fi
  # Make Incus's own dnsmasq allowlist-only, every run (so the list can't drift).
  # key=value form (the "key value" form is deprecated); $raw carries real
  # newlines from the command substitution, preserved as one argument.
  incus network set "$NET" "raw.dnsmasq=$raw"
}

# Linux interface names are limited to 15 bytes. The project name ends with
# the stable eight-digit hash from devvm.sh. The owner tag detects collisions.
project_bridge() {
  local hash=${name##*-}
  [[ $hash =~ ^[0-9a-f]{8}$ ]] || { echo "invalid project name: $name" >&2; return 1; }
  printf 'dvmp-%s' "$hash"
}

ensure_project_network() {
  local net=$1 raw
  raw="$(build_raw_dnsmasq)" || return 1
  if ! incus network show "$net" >/dev/null 2>&1; then
    # Incus selects a free subnet from its IPv4 pool and persists the choice.
    create_project_network "$net" "$raw" ||
      incus network show "$net" >/dev/null
  fi
  [[ $(incus network get "$net" user.devvm.owner) == "$name" ]] || {
    echo "bridge $net is owned by another project" >&2; return 1;
  }
  incus network set "$net" "raw.dnsmasq=$raw"
}

create_project_network() {
  incus network create "$1" ipv4.address=auto ipv4.nat=false ipv4.firewall=false \
    ipv6.address=none dns.mode=none "user.devvm.owner=$name" "raw.dnsmasq=$2"
}

refresh_project_dns() {
  local nets raw net
  raw="$(build_raw_dnsmasq)" || return 1
  nets="$(incus network list --format json | jq -r '.[] |
    select(.name | test("^dvmp-[0-9a-f]{8}$")) |
    select(.config["user.devvm.owner"] != null) | .name')"
  while IFS= read -r net; do
    [[ -n $net ]] && incus network set "$net" "raw.dnsmasq=$raw"
  done <<< "$nets"
  return 0
}

ensure_project_nic() {
  local net=$1 current
  current="$(incus config device get "$name" eth0 network)"
  [[ $current != "$net" ]] || return 0
  if [[ $current != "$NET" ]]; then
    echo "$name has an unexpected eth0 network '$current'; check its NIC before starting it" >&2
    return 1
  fi
  if is_running; then
    echo "Stop $name once with devvm stop, then run devvm up to migrate its legacy network." >&2
    return 1
  fi
  incus config device set "$name" eth0 "network=$net"
}

# Incus merges profile devices and config into the instance. A local eth0 on
# the right bridge is insufficient if a profile also supplies another NIC or a
# share, or raw.* config (raw.qemu, raw.apparmor, ...) that Incus passes through
# without listing it as a device. Only raw.* passes arbitrary QEMU/AppArmor/LXC
# input; other VM keys (security.*, limits.*) don't add a network path, and an
# allowlist of every key would break across Incus versions.
check_project_devices() {
  local net=$1 instance raw
  instance="$(incus list "$name" --format json | jq -c --arg name "$name" '[.[] | select(.name == $name)] | .[0] // empty')"
  if ! jq -e --arg net "$net" '
    def root_disk: .type == "disk" and .path == "/" and
      (.pool // "") != "" and (.source // "") == "";
    .expanded_devices |
      .eth0.type == "nic" and .eth0.network == $net and
      ([.[] | select(.type != "none")] | length == 2 and any(.[]; root_disk))
  ' <<<"${instance:-null}" >/dev/null 2>&1; then
    echo "Expected one managed root disk and only the project NIC on $net. Inspect: incus config show $name --expanded" >&2
    return 1
  fi
  if ! raw="$(jq -er '.expanded_config | objects | [keys[] | select(startswith("raw."))] | join(", ")' <<<"$instance")"; then
    echo "Could not read the effective config of $name. Inspect: incus config show $name --expanded" >&2
    return 1
  fi
  if [[ -n $raw ]]; then
    echo "$name has raw Incus config devvm cannot check: $raw. Remove it from the instance or its profiles. Inspect: incus config show $name --expanded" >&2
    return 1
  fi
  prepared_image="$(jq -r '.config["image.devvm.base"] // ""' <<<"$instance")"
}

remove_project() {
  local net
  net="$(project_bridge)"
  if incus info "$name" >/dev/null 2>&1; then incus delete -f "$name"; fi
  if incus network show "$net" >/dev/null 2>&1; then
    [[ $(incus network get "$net" user.devvm.owner) == "$name" ]] || {
      echo "leaving bridge $net owned by another project" >&2; return 1;
    }
    incus network delete "$net"
  fi
}

local_base_image() {
  incus image list local: "$BASE_ALIAS" --format json |
    jq -c --arg alias "$BASE_ALIAS" '.[] | select(any(.aliases[]?; .name == $alias))'
}

base_fingerprint() {
  jq -r --arg alias "$BASE_ALIAS" '
    select(.type == "virtual-machine" and .public == false and .properties["devvm.base"] == $alias)
    | .fingerprint | select(test("^[0-9a-f]{64}$"))
  ' <<<"$1"
}

fits_base_disk() {
  local size=${1/%kB/KB} requested minimum
  requested="$(numfmt --from=auto --suffix=B "${size/% bytes/B}" 2>/dev/null)" || return 1
  minimum="$(numfmt --from=auto --suffix=B "$BASE_DISK")"
  [ "${requested%B}" -ge "${minimum%B}" ] 2>/dev/null
}

create_if_absent() {
  incus info "$name" >/dev/null 2>&1 && return 0
  local image="$IMAGE" disk="${DEVVM_DISK:-40GiB}" base fingerprint
  if [[ $(incus remote get-default) == local ]] && fits_base_disk "$disk"; then
    if base="$(local_base_image)"; then
      fingerprint="$(base_fingerprint "$base")"
      if [[ -n $fingerprint ]]; then image="local:$fingerprint"; fi
    else
      echo "Could not read the local base image; using bare Ubuntu." >&2
    fi
  fi
  echo "Creating $name (stopped) ..."
  # init (not launch) so egress is enforced before first boot. CLONE-ONLY: no
  # disk device, so the host FS is never reachable from the guest.
  incus init "$image" "$name" --vm \
    -c "limits.cpu=${DEVVM_CPUS:-4}" -c "limits.memory=${DEVVM_MEMORY:-8GiB}" \
    -d "root,size=$disk" -c boot.autostart=false \
    --network "$1"
  # Project VMs remain stopped until requested. The firewall unit also
  # protects a guest started directly through Incus after a host reboot.
  # Nested virt for minikube's kvm2 depends on HOST nested virt being on
  # (kvm_intel/amd nested=1); there's no per-instance VM flag. docker driver
  # needs no nesting. VERIFY on the target host.
}

is_running() { local s; s="$(incus info "$name" 2>/dev/null)"; printf '%s' "$s" | grep -qi 'Status: RUNNING'; }

# The account work happens under in the guest: `dev` once guest-setup.sh has run
# (Claude's --dangerously-skip-permissions and minikube's docker driver both
# refuse root), root in a bare VM.
guest_user() { incus exec "$name" -- id -u dev >/dev/null 2>&1 && echo dev || echo root; }

clone_repo() {
  [ -n "$repo" ] || { echo "no git origin in \$PWD; starting empty workspace"; return 0; }
  # Only https:// is cloneable (SSH has no keys/egress; reject ext::/git:: etc.).
  case "$repo" in
    https://*) ;;
    *) echo "origin '$repo' is not https://; skipping clone (use the HTTPS URL)." >&2; return 0 ;;
  esac
  # Strip any embedded userinfo (user:token@host) so creds don't reach the guest/argv.
  repo="$(printf '%s' "$repo" | sed -E 's#^https://[^/?\#]*@#https://#')"
  local base; base="$(basename "${repo%.git}")"
  [[ "$base" =~ ^[A-Za-z0-9._-]+$ ]] && [ "$base" != . ] && [ "$base" != .. ] \
    || { echo "refusing odd repo dir name derived from origin: '$base'" >&2; return 1; }
  # Bare VM (guest-setup.sh not run yet): no dev user/git to clone with. The
  # next `devvm` clones once it has.
  [ "$(guest_user)" = dev ] || return 0
  local uid gid home=/home/dev
  uid="$(incus exec "$name" -- id -u dev)"; gid="$(incus exec "$name" -- id -g dev)"
  local dir="$home/workspace/$base"
  incus exec "$name" -- test -d "$dir/.git" >/dev/null 2>&1 && return 0
  echo "Cloning into the guest ($dir) ..."
  # NO credentials are passed in: devvm never handles a GitHub token. A public
  # repo clones here; a private one fails, which is NOT fatal — you authenticate
  # inside the VM with whatever scoped token that VM should hold, then clone.
  # repo/dir are positional args ($1..), never spliced into the string.
  incus exec "$name" --user "$uid" --group "$gid" --env "HOME=$home" --cwd "$home" -- \
    sh -c 'mkdir -p "$1" && GIT_TERMINAL_PROMPT=0 git clone -- "$2" "$3"' _ "$home/workspace" "$repo" "$dir" \
    || echo "clone skipped (private repo?). In the VM: gh auth login --with-token && gh auth setup-git && git clone $repo" >&2
  return 0
}

wait_agent() {
  for _ in $(seq 1 150); do incus exec "$name" -- true >/dev/null 2>&1 && return 0; sleep 2; done
  echo "guest agent not ready after 5 minutes. Check incus list and retry devvm up on the same VM." >&2
  return 1
}

wait_cloud_init() {
  local rc
  incus exec "$name" -T -- timeout 120 cloud-init status --wait || {
    rc=$?
    echo "cloud-init did not finish cleanly for $name (exit $rc). Inspect: incus exec $name -- cloud-init status --long" >&2
    return "$rc"
  }
}

# Re-apply the allowlist to DNS + the proxy + the nft rules. Touches no VM, so
# running guests pick the change up live.
apply_egress() {
  # Run the ROOT-OWNED installed copy, not the checkout.
  local egress=/usr/local/lib/devvm/host-egress.sh
  [ -x "$egress" ] || { echo "host egress not installed; from a trusted safeclaude checkout run sudo ./vm/install-host.sh" >&2; exit 1; }
  sudo "$egress"
}

prepare_project() {
  local net
  need; ensure_network
  net="$(project_bridge)"
  ensure_project_network "$net"
  if [[ $verb == ensure ]]; then create_if_absent "$net"; fi
  ensure_project_nic "$net"
  check_project_devices "$net"
  apply_egress
  # Image downloads and the sudo prompt can take minutes after bridge setup.
  # Leave shared egress rules in force for running guests if this check fails.
  check_host_dnsmasq
}

start_with_egress() {
  prepare_project
  is_running || incus start "$name"
  wait_agent
}

cmd_ensure() {
  start_with_egress
  if [[ $prepared_image == "$BASE_ALIAS" ]]; then
    wait_cloud_init
  fi
  [ "$(guest_user)" = dev ] \
    || echo "NOTE: $name is a bare VM (root shell). Exit and run devvm upgrade from this project on the host to install the base setup." >&2
  clone_repo
}

install_guest_base() {
  # Stage only named distribution files; never copy a project clone or host
  # environment. Keep companion scripts next to guest-setup as in a checkout.
  local files=(guest-setup.sh)
  if [ -f "$VMDIR/gh-auth-setup" ]; then files+=(gh-auth-setup); fi
  tar -C "$VMDIR" -cf - "${files[@]}" | incus exec "$name" -T -- bash -ceu '
    stage=$(mktemp -d)
    cleanup() { rm -rf -- "$stage"; }
    trap cleanup EXIT
    tar -xf - -C "$stage"
    bash "$stage/guest-setup.sh"
  '
}

cmd_rebuild_image() (
  need
  [[ $(incus remote get-default) == local ]] || {
    echo "devvm rebuild-image requires the local Incus remote." >&2; return 1;
  }
  local previous old pool nonce net raw project result fingerprint payload
  local vm_created=false net_created=false
  previous="$(local_base_image)"
  old="$(base_fingerprint "$previous")"
  if [[ -n $previous && -z $old ]]; then
    echo "Refusing to replace an unrelated image at $BASE_ALIAS." >&2
    return 1
  fi
  pool="$(incus profile device get default root pool)"
  [[ -n $pool ]] || { echo "The default Incus profile needs a managed root storage pool." >&2; return 1; }
  nonce="$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')"
  # Use the same bridge naming and device checks as a project VM.
  name="dvmbase-build-$nonce-${nonce:0:8}"
  net="$(project_bridge)"
  cleanup_builder() {
    local rc=$?
    trap - EXIT
    if "$vm_created"; then incus delete -f "$name" || rc=1; fi
    if "$net_created"; then incus network delete "$net" || rc=1; fi
    exit "$rc"
  }
  trap cleanup_builder EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM

  ensure_network
  raw="$(build_raw_dnsmasq)"
  create_project_network "$net" "$raw"
  net_created=true
  # Use the pool, not the profile: no host devices, cloud-init data or secrets.
  incus init "$IMAGE" "$name" --vm --no-profiles --storage "$pool" --network "$net" \
    -d "root,size=$BASE_DISK" -c limits.cpu=2 -c limits.memory=3GiB -c boot.autostart=false </dev/null
  vm_created=true
  check_project_devices "$net"
  apply_egress
  check_host_dnsmasq
  incus start "$name"
  wait_agent
  wait_cloud_init
  install_guest_base

  incus exec "$name" -T -- bash -se <<'GUEST'
systemctl stop docker.socket docker.service containerd.service systemd-random-seed.service
rm -rf /var/lib/docker /var/lib/containerd
rm -f /etc/docker/key.json /var/lib/dbus/machine-id /var/lib/systemd/random-seed /etc/ssh/ssh_host_*
rm -f /root/.bash_history /home/dev/.bash_history
apt-get clean
rm -rf /var/lib/apt/lists/*
cloud-init clean --logs --seed --machine-id
sync
fstrim --quiet-unsupported /
# The agent's certificates live on the instance config drive, not the guest disk.
# Incus creates a new drive for each VM initialized from the image.
GUEST
  incus stop "$name" --timeout 120
  # Keep the QCOW2 separate so dir pools don't extract it before each import.
  result="$(LC_ALL=C incus publish "$name" local: --quiet --format split --compression none "devvm.base=$BASE_ALIAS" \
    "description=SafeClaude Ubuntu 24.04 base")"
  fingerprint="${result##* }"
  [[ $fingerprint =~ ^[0-9a-f]{64}$ ]] || {
    echo "Could not read the published image fingerprint: $result" >&2; return 1;
  }
  if [[ -z $old ]]; then
    incus image alias create "local:$BASE_ALIAS" "$fingerprint"
  else
    # Retarget in one operation; never remove the last usable alias on failure.
    project="$(incus project get-current local: | jq -sRr 'rtrimstr("\n") | @uri')"
    payload="$(jq -cn --arg target "$fingerprint" '{target: $target}')"
    incus query -X PATCH -d "$payload" "local:/1.0/images/aliases/$BASE_ALIAS?project=$project"
    echo "Previous image retained at $old."
  fi
  echo "New project VMs will use $BASE_ALIAS ($fingerprint)."
)

cmd_upgrade() {
  need
  incus info "$name" >/dev/null                  # upgrade only an existing instance
  start_with_egress
  install_guest_base
  # Setup's idempotent install steps skip an existing Docker or Claude. Bring
  # those forward too, preserving the locally installed Docker package family.
  incus exec "$name" -T -- bash -se <<'GUEST'
packages=()
for pkg in docker-ce docker-ce-cli containerd.io docker-buildx-plugin docker-compose-plugin docker.io; do
  if [ "$(dpkg-query -W -f='${db:Status-Status}' "$pkg" 2>/dev/null)" = installed ]; then
    packages+=("$pkg")
  fi
done
if [ "${#packages[@]}" -gt 0 ]; then
  DEBIAN_FRONTEND=noninteractive apt-get install -y --only-upgrade "${packages[@]}"
fi
su - dev -s /bin/bash -c 'exec "$HOME/.local/bin/claude" update'
GUEST
}

cmd_shell() {
  need
  # Login shell as the unprivileged `dev` user (docker group + passwordless sudo;
  # the egress boundary is on the host, so guest sudo can't weaken it). The guest's
  # /etc/profile.d/devvm-workspace.sh cd's into the clone. Plain `su -` (no -c)
  # keeps the tty and job control.
  if [ "$(guest_user)" = dev ]; then exec incus exec "$name" -- su - dev; fi
  # No dev user: root shell. A bare VM lands in /root; a VM from before the dev
  # user existed still lands in its single clone under /root/workspace.
  exec incus exec "$name" -- bash -lc 'd=(/root/workspace/*/); [ ${#d[@]} -eq 1 ] && [ -d "${d[0]}" ] && cd "${d[0]}"; exec bash -l'
}

case "$verb" in
  ensure) cmd_ensure ;;
  refresh) need; ensure_network; refresh_project_dns; apply_egress ;;
  shell)  cmd_shell ;;
  list)
    if [[ -x "$VMDIR/devvm-list" ]]; then exec "$VMDIR/devvm-list"; fi
    need
    incus list 'devvm-' type=virtual-machine -c ns --format compact ;;
  stats)  need; exec /usr/bin/python3 -IB "$VMDIR/lib/stats.py" ;;
  upgrade) cmd_upgrade ;;
  rebuild-image) cmd_rebuild_image ;;
  snapshot) need; incus snapshot create "$name" "${5:?missing snapshot label}" </dev/null ;;
  restore)
    need
    label="${5:?missing snapshot label}"
    incus snapshot show "$name" "$label" >/dev/null
    # A running VM may restart during restore. Reapply enforcement first,
    # and keep today's NICs, boot policy and sizing even for legacy snapshots.
    prepare_project
    incus snapshot restore "$name" "$label" --diskonly
    if is_running; then
      wait_agent
      # The Incus agent can answer while Ubuntu is still booting and an
      # immediate graceful stop can miss its ACPI shutdown request.
      incus exec "$name" -- sh -c '
        state=$(timeout 120 systemctl is-system-running --wait)
        case "$state" in running|degraded) exit 0 ;; esac
        echo "guest boot did not finish after restore (state: ${state:-unknown})" >&2
        exit 1
      '
    fi ;;
  doctor) need
    # shellcheck source=/dev/null
    source "$VMDIR/lib/doctor.sh"
    cmd_doctor "$name" ;;
  ssh-config|cp) exec "$VMDIR/drivers/incus-editor.sh" "$verb" "$name" "$VMDIR" "${@:5}" ;;
  stop)   need; incus stop "$name" ;;
  rm)     need; remove_project ;;
  clean)  need; exec /usr/bin/python3 -IB "$VMDIR/lib/clean.py" "${@:5}" ;;
  *) echo "unknown verb: $verb" >&2; exit 1 ;;
esac
