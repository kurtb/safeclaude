#!/usr/bin/env bash
# Exercise the release archive on a disposable GitHub-hosted Ubuntu runner.
set -euo pipefail
if (( $# > 1 )) || [[ $# == 1 && $1 != --check-cli-upgrade ]]; then
  echo "usage: $0 [--check-cli-upgrade]" >&2
  exit 2
fi
ci=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${RUNNER_TEMP:?}/devvm-XXXXXX")
trap 'rm -rf "$work"' EXIT
export fixture="$work"
tag=v9.0.0
commit=$(git -C "$ci" rev-parse HEAD)
mkdir "$work/bin" "$work/$tag"
ln -s "$ci/../vm/test/release-curl.sh" "$work/bin/curl"
ln -s "$ci/../vm/test/release-provenance.sh" "$work/bin/git"
ln -s "$ci/../vm/test/release-provenance.sh" "$work/bin/gh"
echo "https://github.com/kurtb/safeclaude/releases/tag/$tag" > "$work/latest"
cd "$work/$tag"
go run -C "$ci/../vm" ./test/package-vm "$PWD"
if [[ ${1-} == --check-cli-upgrade ]]; then
  echo "Checking release reproducibility with dirty and untracked files"
  git clone -q --no-checkout "$ci/.." "$work/dirty"
  git -C "$work/dirty" checkout -q --detach "$commit"
  echo '# dirty' >> "$work/dirty/vm/install.sh"
  echo 'invalid Go' >> "$work/dirty/vm/cmd/devvm/main.go"
  touch "$work/dirty/vm/untracked"
  mkdir "$work/rebuild"
  go run -C "$work/dirty/vm" ./test/package-vm "$work/rebuild"
  for asset in install.sh devvm.tar.gz devvm.tar.gz.sha256 devvm-release-linux-{amd64,arm64}; do
    cmp "$asset" "$work/rebuild/$asset"
  done
fi
printf '%s\trefs/tags/%s\n' "$commit" "$tag" >refs
{ printf '%s\n' "$commit"; sha256sum devvm.tar.gz devvm-release-linux-{amd64,arm64}; } >release-provenance.json
sha256sum -c devvm.tar.gz.sha256
tar -xzf devvm.tar.gz
test -f devvm/.release-bundle
cmp install.sh devvm/install.sh
for excluded in test drivers \
  lib/{doctor,guest-doctor,guest-editor-setup,host-egress,host-firewall}.sh host/install-{egress,packages}.sh; do
  test ! -e "devvm/$excluded" || { echo "Unexpected release file: $excluded" >&2; exit 1; }
done
arch=$(dpkg --print-architecture)
bundle="$PWD/devvm/bin/linux-$arch"
if [[ ${1-} == --check-cli-upgrade ]]; then
  sudo /usr/bin/python3 -IB "$ci/../vm/test/install-host-test.py"
  status=0
  ./devvm/install-host.sh --invalid 2>"$work/error" || status=$?
  [[ $status == 2 ]]
  grep -Fq 'usage: ./devvm/install-host.sh' "$work/error"
  status=0
  ./devvm/install-host.sh --skip-packages 2>"$work/error" || status=$?
  [[ $status == 1 ]]
  grep -Fq 'run as root: sudo ./devvm/install-host.sh' "$work/error"
  DEVVM_GUEST_BINARY="$bundle/devvm-guest" python3 -B "$ci/../vm/test/guest-personal-test.py"
fi

# python-apt needs a URI with a site to check the package origin.
mirror=http://azure.archive.ubuntu.com/ubuntu/
if [[ $arch == arm64 ]]; then mirror=http://ports.ubuntu.com/ubuntu-ports/; fi
sudo sed -i "s|mirror+file:/etc/apt/apt-mirrors.txt|$mirror|g" /etc/apt/sources.list.d/ubuntu.sources
# The runner grants write access to local tool dirs. The installer requires
# root-owned parent paths for its privileged runtime.
sudo chown root:root /usr/local /usr/local/lib /usr/local/bin
sudo chmod go-w /usr/local /usr/local/lib /usr/local/bin
# Exercise the piped entry point with real sudo and without setup-go on PATH.
ln -s /usr/bin/{awk,bash,cat,chmod,cp,dpkg,env,grep,mktemp,rm,sha256sum,sudo,timeout,uname} "$work/bin/"
install_release() (
  export PATH="$work/bin"
  if command -v go; then echo "Unexpected Go toolchain on installer PATH" >&2; exit 1; fi
  cat install.sh | bash
  if compgen -G '/var/lib/devvm-verifier.*' || compgen -G '/var/lib/devvm-install.*'; then
    echo "Release staging was not cleaned up" >&2
    exit 1
  fi
)
install_release
sudo ./devvm/install-host.sh --check
if [[ ${1-} == --check-cli-upgrade ]]; then
  check_cli_binary() {
    local installed=/usr/local/lib/devvm name
    echo "Checking the Go runtime after $1"
    test "$EUID" -ne 0
    test "$(readlink -f /usr/local/bin/devvm)" = "$installed/devvm"
    for name in devvm devvm-host-network devvm-guest; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      cmp "$bundle/$name" "$installed/$name"
    done
    for name in guest-{setup,tools,cloud-tools,personal}.sh gh-auth-setup; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      cmp "devvm/$name" "$installed/$name"
    done
    for name in host-egress.sh host-firewall.sh; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      test ! -L "$installed/$name"
      cmp "$bundle/devvm-host-network" "$installed/$name"
    done
    systemctl show -p ExecStart --value devvm-firewall.service |
      grep -F "argv[]=$installed/devvm-host-network firewall --restore ;"
    for name in ExecStartPost ExecReload ExecStopPost; do
      systemctl show -p "$name" --value nftables.service |
        grep -F "argv[]=$installed/devvm-host-network firewall --restore ;"
    done
    test ! -e "$installed/devvm-list"
    (cd "$ci/../vm" && go test -count=1 ./test/cli -args -installed)
    for name in linux-incus darwin-lima windows-wsl2; do
      test ! -e "$installed/drivers/$name.sh"
    done
  }
  check_cli_binary "fresh release install"

  echo "Checking refusal to replace an unrelated launcher"
  sudo rm /usr/local/bin/devvm
  sudo install -m 0755 /usr/bin/false /usr/local/bin/devvm
  if refusal=$(sudo ./devvm/install-host.sh --skip-packages 2>&1); then
    echo "Unexpectedly accepted an unrelated launcher" >&2
    exit 1
  fi
  grep -F 'refusing to overwrite unrelated /usr/local/bin/devvm' <<<"$refusal"
  cmp /usr/bin/false /usr/local/bin/devvm

  echo "Preparing the legacy runtime layout with the original launcher"
  cat >"$work/launcher" <<'LAUNCHER'
#!/bin/sh
exec /usr/local/lib/devvm/devvm.sh "$@"
LAUNCHER
  sudo install -m 0755 "$work/launcher" /usr/local/bin/devvm
  installed=/usr/local/lib/devvm
  sudo rm "$installed"/{devvm,devvm-host-network,devvm-guest}
  sudo install -d -m 0755 "$installed/drivers"
  for name in darwin-lima windows-wsl2 linux-incus; do
    sudo install -m 0755 /usr/bin/false "$installed/drivers/$name.sh"
  done
  for name in devvm-list host-egress.sh host-firewall.sh; do
    sudo install -m 0755 /usr/bin/false "$installed/$name"
  done
  install_release
  check_cli_binary "upgrade from the legacy layout"
  sudo ./devvm/install-host.sh --skip-packages
  check_cli_binary "release reinstall"
fi
