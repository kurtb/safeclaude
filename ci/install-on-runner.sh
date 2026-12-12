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
"$ci/package-vm.sh" "$PWD"
if [[ ${1-} == --check-cli-upgrade ]]; then
  mkdir "$work/rebuild"
  "$ci/package-vm.sh" "$work/rebuild"
  echo "Checking release archive reproducibility"
  cmp devvm.tar.gz "$work/rebuild/devvm.tar.gz"
fi
printf '%s\trefs/tags/%s\n' "$commit" "$tag" >refs
{ printf '%s\n' "$commit"; cat devvm.tar.gz.sha256; } >release-provenance.json
sha256sum -c devvm.tar.gz.sha256
tar -xzf devvm.tar.gz

# python-apt needs a URI with a site to check the package origin.
mirror=http://azure.archive.ubuntu.com/ubuntu/
if [[ $(dpkg --print-architecture) == arm64 ]]; then mirror=http://ports.ubuntu.com/ubuntu-ports/; fi
sudo sed -i "s|mirror+file:/etc/apt/apt-mirrors.txt|$mirror|g" /etc/apt/sources.list.d/ubuntu.sources
# The runner grants write access to local tool dirs. The installer requires
# root-owned parent paths for its privileged runtime.
sudo chown root:root /usr/local /usr/local/lib /usr/local/bin
sudo chmod go-w /usr/local /usr/local/lib /usr/local/bin
# Exercise the piped entry point as the runner user, including real sudo.
PATH="$work/bin:$PATH" bash < install.sh
sudo ./devvm/install-host.sh --check
if [[ ${1-} == --check-cli-upgrade ]]; then
  check_release_binaries() {
    local installed=/usr/local/lib/devvm/devvm-list
    local network=/usr/local/lib/devvm/devvm-host-network
    local bundle="devvm/bin/linux-$(dpkg --print-architecture)"
    echo "Checking native helpers after $1"
    test "$(stat -c '%u:%g:%a' "$installed")" = 0:0:755
    test "$(stat -c '%u:%g:%a' "$network")" = 0:0:755
    cmp "$bundle/devvm-list" "$installed"
    cmp "$bundle/devvm-host-network" "$network"
    bash "$ci/test-devvm-list.sh" "$ci/../vm/devvm.sh" /usr/local/bin/devvm
  }
  check_release_binaries "fresh release install"

  echo "Checking devvm list with the shell-only layout"
  mv devvm/.release-bundle "$work/"
  mv devvm/bin "$work/compiled"
  sudo ./devvm/install-host.sh --skip-packages
  test ! -e /usr/local/lib/devvm/devvm-list
  test ! -e /usr/local/lib/devvm/devvm-host-network
  bash "$ci/test-devvm-list.sh" "$ci/../vm/devvm.sh" /usr/local/bin/devvm
  echo "Checking that a checkout with an unrelated bin directory still installs"
  mkdir devvm/bin
  sudo ./devvm/install-host.sh --skip-packages
  test ! -e /usr/local/lib/devvm/devvm-list
  rmdir devvm/bin
  mv "$work/compiled" devvm/bin
  mv "$work/.release-bundle" devvm/

  PATH="$work/bin:$PATH" bash < install.sh
  check_release_binaries "upgrade from the shell-only layout"
  sudo ./devvm/install-host.sh --skip-packages
  check_release_binaries "release reinstall"
fi
