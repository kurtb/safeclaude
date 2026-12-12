#!/usr/bin/env bash
# Guest setup for a devvm VM — run by hand INSIDE the VM, as root:
#
#   apt-get update && apt-get install -y git
#   git clone https://github.com/kurtb/safeclaude.git
#   bash safeclaude/vm/guest-setup.sh
#
# A new VM is a bare Ubuntu machine: nothing is installed at boot. This script
# installs only what every project needs (git, gh, Docker, Claude Code) and
# creates the unprivileged `dev` user. A project's own toolchain is the project's
# job (a bootstrap command in the repo).
#
# Runs in the foreground so failures are visible, and is IDEMPOTENT: re-run it
# any time; finished steps are skipped. Everything it downloads goes through the
# host egress allowlist.
set -euo pipefail
[ "$(id -u)" = 0 ] || { echo "run as root (in the VM): sudo bash $0" >&2; exit 1; }
step() { printf '\n==> %s\n' "$*"; }

if systemctl is-active --quiet systemd-resolved.service; then
  step "Guest DNS cache"
  # A cached CNAME can outlive its address, sending the next lookup to an
  # off-list alias. Let the bridge resolve the original name and cache replies.
  install -d -m 0755 /etc/systemd/resolved.conf.d
  printf '[Resolve]\nCache=no\n' > /etc/systemd/resolved.conf.d/60-devvm-no-cache.conf
  systemctl restart systemd-resolved.service
fi

step "Base packages (curl, git, jq, gh)"
export DEBIAN_FRONTEND=noninteractive
apt-get update
apt-get install -y ca-certificates curl git jq gh

step "Guest-local GitHub login helper (not a login)"
# A host upgrade may stream this script on stdin after installing the helper.
if [[ -n ${BASH_SOURCE[0]:-} ]]; then
  install -m 0755 "$(dirname -- "${BASH_SOURCE[0]}")/gh-auth-setup" /usr/local/bin/gh-auth-setup
elif [[ ! -x /usr/local/bin/gh-auth-setup ]]; then
  echo "Install the accompanying gh-auth-setup at /usr/local/bin/gh-auth-setup before streaming guest-setup.sh." >&2
  exit 1
fi

step "Docker"
if command -v docker >/dev/null 2>&1; then
  echo "already installed: $(docker --version)"
else
  # Use the same signed APT repo as the old installer, without depending on
  # the separate get.docker.com endpoint. Keep its source path for retries.
  (
    . /etc/os-release
    suite=${UBUNTU_CODENAME:-${VERSION_CODENAME:?}}
    arch=$(dpkg --print-architecture)
    repo=https://download.docker.com/linux/ubuntu
    keyring=/etc/apt/keyrings/docker.asc
    key=$(mktemp)
    trap 'rm -f -- "$key"' EXIT
    curl --proto '=https' --proto-redir '=https' -fsSL --retry 3 "$repo/gpg" -o "$key"
    install -d -m 0755 /etc/apt/keyrings
    install -m 0644 "$key" "$keyring"
    printf 'deb [arch=%s signed-by=%s] %s %s stable\n' "$arch" "$keyring" "$repo" "$suite" \
      > /etc/apt/sources.list.d/docker.list
    apt-get -o APT::Update::Error-Mode=any update
    apt-get install -y docker-ce docker-ce-cli containerd.io docker-ce-rootless-extras \
      docker-buildx-plugin docker-compose-plugin docker-model-plugin
  )
fi

# Work happens as `dev`, not root: Claude Code refuses
# --dangerously-skip-permissions as root, and minikube's docker driver refuses
# root too. Passwordless sudo is fine HERE (unlike the container): the egress
# boundary is enforced on the host, where guest root can't reach it.
step "User 'dev' (docker group, passwordless sudo)"
id dev >/dev/null 2>&1 || useradd -m -s /bin/bash dev
usermod -aG docker dev
printf 'dev ALL=(ALL) NOPASSWD:ALL\n' > /etc/sudoers.d/dev
chmod 0440 /etc/sudoers.d/dev
install -d -o dev -g dev -m 0755 /home/dev/workspace

# On login, land in the project: the single clone if there is exactly one, else
# the workspace root.
cat > /etc/profile.d/devvm-workspace.sh <<'PROFILE'
if [ "$(id -un)" = dev ] && [ -d "$HOME/workspace" ]; then
  _n=0
  for _d in "$HOME"/workspace/*/; do
    [ -d "$_d" ] && _n=$((_n+1)) && _one="$_d"
  done
  if [ "$_n" = 1 ]; then cd "$_one"; else cd "$HOME/workspace"; fi
  unset _n _d _one
fi
PROFILE
chmod 0644 /etc/profile.d/devvm-workspace.sh

step "Claude Code (for dev)"
if [ -x /home/dev/.local/bin/claude ]; then
  echo "already installed"
else
  # Same installer as the container image; lands in ~/.local/bin, which Ubuntu's
  # ~/.profile puts on PATH at login.
  # pipefail INSIDE the su shell (the outer setting doesn't carry over), so a
  # failed download fails the script instead of feeding bash an empty installer.
  su - dev -s /bin/bash -c 'set -o pipefail; curl -fsSL --retry 3 https://claude.ai/install.sh | bash'
fi
[ -x /home/dev/.local/bin/claude ] \
  || { echo "FAILED: Claude Code did not install (/home/dev/.local/bin/claude is missing). Fix the cause above and re-run this script." >&2; exit 1; }

step "Done"
echo "docker: $(docker --version)"
echo "claude: $(su - dev -s /bin/bash -c 'claude --version')"
echo "Next: exit, re-enter with 'devvm shell' (now logs in as dev), then: gh-auth-setup; claude login"
