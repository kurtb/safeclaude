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
ln -s "$ci/../test/release-curl.sh" "$work/bin/curl"
cd "$work/$tag"
"$ci/package-vm.sh" "$PWD" "$tag"
if [[ ${1-} == --check-cli-upgrade ]]; then
  echo "Checking release downloads against a dirty checkout of $commit"
  git clone -q --no-checkout "$ci/.." "$work/dirty"
  git -C "$work/dirty" checkout -q --detach "$commit"
  echo '# dirty' >> "$work/dirty/vm/install.sh"
  echo 'invalid Go' >> "$work/dirty/cmd/devvm/main.go"
  touch "$work/dirty/vm/untracked"
  mkdir "$work/rebuild"
  "$work/dirty/ci/package-vm.sh" "$work/rebuild" "$tag"
  for asset in install.sh devvm.tar.gz devvm.tar.gz.sha256 devvm-release-linux-{amd64,arm64}; do
    cmp "$asset" "$work/rebuild/$asset"
  done
fi
sha256sum -c devvm.tar.gz.sha256
tar -xzf devvm.tar.gz
cmp install.sh devvm/install.sh
test -z "$(find devvm -name '*.go' -o -name '*.py')"
for path in drivers go.mod cmd internal ci test; do
  test ! -e "devvm/$path"
done
diff -u <(printf '%s\n' linux-amd64/devvm linux-arm64/devvm) <(find devvm/bin ! -type d -printf '%P\n' | LC_ALL=C sort)
for arch in amd64 arm64; do
  cmp "devvm/bin/linux-$arch/devvm" "devvm-release-linux-$arch"
done
arch=$(dpkg --print-architecture)
bundle="$PWD/devvm/bin/linux-$arch"
if [[ ${1-} == --check-cli-upgrade ]]; then
  sudo /usr/bin/python3 -IB "$ci/../test/install-host-test.py"
  status=0
  ./devvm/install-host.sh --invalid 2>"$work/error" || status=$?
  [[ $status == 2 ]]
  grep -Fq 'usage: ./devvm/install-host.sh' "$work/error"
  status=0
  ./devvm/install-host.sh --skip-packages 2>"$work/error" || status=$?
  [[ $status == 1 ]]
  grep -Fq 'run as root: sudo ./devvm/install-host.sh' "$work/error"
  cp "$bundle/devvm" "$work/devvm-guest"
  DEVVM_GUEST_BINARY="$work/devvm-guest" python3 -B "$ci/../test/guest-personal-test.py"
fi

# The package origin check needs a URI with a site.
mirror=http://azure.archive.ubuntu.com/ubuntu/
if [[ $arch == arm64 ]]; then mirror=http://ports.ubuntu.com/ubuntu-ports/; fi
sources=/etc/apt/sources.list.d/ubuntu.sources
if [[ ! -f $sources ]]; then sources=/etc/apt/sources.list; fi
sudo sed -i "s|mirror+file:/etc/apt/apt-mirrors.txt|$mirror|g" "$sources"
# The runner grants write access to local tool dirs. The installer requires
# root-owned parent paths for its privileged runtime.
sudo chown root:root /usr/local /usr/local/lib /usr/local/bin
sudo chmod go-w /usr/local /usr/local/lib /usr/local/bin
# Only core utilities, a downloader and sudo are visible to the bootstrap.
ln -s /usr/bin/{bash,cat,cp,mktemp,rm,sha256sum,uname} "$work/bin/"
cat > "$work/bin/sudo" <<'SUDO'
#!/bin/bash
echo sudo >> "${fixture:?}/calls"
case ${TEST_SUDO:-} in
  deny) exit 1 ;;
  corrupt) echo changed | /usr/bin/sudo "$@" ;;
  *) exec /usr/bin/sudo "$@" ;;
esac
SUDO
chmod +x "$work/bin/sudo"
test "$EUID" -ne 0
mkdir "$work/tmp"
bootstrap() (
  export PATH="$work/bin" TMPDIR="$work/tmp"
  : > "$work/calls"
  : > "$work/downloads"
  cat install.sh | bash
)
check_staging() {
  if compgen -G '/var/lib/devvm-installer.*' || compgen -G '/var/lib/devvm-install.*' ||
      compgen -G '/var/lib/devvm-verifier.*' || compgen -G "$work/tmp/devvm-release.*"; then
    echo "Release staging was not cleaned up" >&2
    exit 1
  fi
}
for failure in fail corrupt; do
  if TEST_DOWNLOAD=$failure bootstrap; then exit 1; fi
  test ! -s "$work/calls"
  check_staging
done
for failure in deny corrupt; do
  if TEST_SUDO=$failure bootstrap > "$work/error" 2>&1; then exit 1; fi
  test "$(cat "$work/calls")" = sudo
  check_staging
done
grep -F 'Staged SafeClaude binary checksum verification failed' "$work/error"
test ! -e /usr/local/bin/devvm
install_release() (
  bootstrap
  test "$(cat "$work/calls")" = sudo
  test "$(cat "$work/downloads")" = "https://github.com/kurtb/safeclaude/releases/download/$tag/devvm-release-linux-$arch"
  check_staging
)
install_release
mv "$work/bin/curl" "$work/bin/wget"
sudo ./devvm/install-host.sh --check
if [[ ${1-} == --check-cli-upgrade ]]; then
  check_cli_binary() {
    local installed=/usr/local/lib/devvm name
    echo "Checking the Go runtime after $1"
    test "$EUID" -ne 0
    test "$(readlink -f /usr/local/bin/devvm)" = "$installed/devvm"
    test "$(stat -c '%u:%G:%a' "$installed/sizing.lock")" = 0:incus-admin:750
    sudo runuser -u nobody -g incus-admin -- flock -n "$installed/sizing.lock" true
    if sudo runuser -u nobody -- flock -n "$installed/sizing.lock" true; then
      echo "An unrelated user could block VM starts" >&2
      exit 1
    fi
    for name in devvm devvm-host-network devvm-guest; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      cmp "$bundle/devvm" "$installed/$name"
    done
    for name in guest-{setup,tools,cloud-tools,personal}.sh gh-auth-setup; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      cmp "devvm/$name" "$installed/$name"
    done
    for name in host-egress.sh host-firewall.sh; do
      test "$(stat -c '%u:%g:%a' "$installed/$name")" = 0:0:755
      test ! -L "$installed/$name"
      cmp "$bundle/devvm" "$installed/$name"
    done
    systemctl show -p ExecStart --value devvm-firewall.service |
      grep -F "argv[]=$installed/devvm-host-network firewall --restore ;"
    for name in ExecStartPost ExecReload ExecStopPost; do
      systemctl show -p "$name" --value nftables.service |
        grep -F "argv[]=$installed/devvm-host-network firewall --restore ;"
    done
    test ! -e "$installed/allowlist.py"
    test ! -e "$installed/host/check-packages.py"
    test ! -e "$installed/devvm-list"
    for name in clean stats host-vscode-settings host-proxy-usage; do
      test ! -e "$installed/lib/$name.py"
      test ! -e "devvm/lib/$name.py"
    done
    for name in linux-incus incus-editor darwin-lima windows-wsl2; do
      test ! -e "$installed/drivers/$name.sh"
    done
    bash "$ci/test-devvm-list.sh" /usr/local/bin/devvm
    bash "$ci/../test/origin-url-test.sh" /usr/local/bin/devvm
    bash "$ci/test-devvm-cli.sh" /usr/local/bin/devvm "$installed/devvm-guest" "$installed/devvm.sh"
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

  echo "Installing the published v1.4.0 runtime over the provisioned host packages"
  (
    mkdir "$work/previous"
    cd "$work/previous"
    for asset in devvm.tar.gz release-provenance.json; do
      curl -fsSL --retry 3 --proto '=https' --proto-redir '=https' -o "$asset" \
        "https://github.com/kurtb/safeclaude/releases/download/v1.4.0/$asset" || {
          echo "Could not download v1.4.0/$asset from GitHub Releases for the upgrade test" >&2
          exit 1
        }
    done
    echo 'f53dc920b76b1680fa6672215d17f837c364aace72d1611c17d882ebc6c410d6  devvm.tar.gz' | sha256sum -c -
    gh attestation verify devvm.tar.gz --hostname github.com --bundle release-provenance.json \
      --repo kurtb/safeclaude --source-ref refs/heads/main \
      --source-digest a299996bc039a53ab6aeeb448905944416842c9c \
      --signer-workflow kurtb/safeclaude/.github/workflows/release.yml --deny-self-hosted-runners
    tar -xzf devvm.tar.gz
    # The previous installer requires the distribution's APT bindings.
    sudo apt-get -o Acquire::Retries=3 install -y python3-apt
    sudo rm /usr/local/bin/devvm
    sudo ./devvm/install-host.sh --skip-packages
    cmp "devvm/bin/linux-$arch/devvm" /usr/local/lib/devvm/devvm
    test -f /usr/local/lib/devvm/host/check-packages.py
  )
  install_release
  check_cli_binary "upgrade from v1.4.0"

  echo "Preparing the legacy runtime layout with the original launcher"
  cat >"$work/launcher" <<'LAUNCHER'
#!/bin/sh
exec /usr/local/lib/devvm/devvm.sh "$@"
LAUNCHER
  sudo rm /usr/local/bin/devvm
  sudo install -m 0755 "$work/launcher" /usr/local/bin/devvm
  installed=/usr/local/lib/devvm
  sudo rm "$installed"/{devvm,devvm-host-network,devvm-guest}
  # Inert stand-ins: upgrade must remove the drivers/list and replace both hooks.
  sudo install -d -m 0755 "$installed/drivers"
  for name in drivers/{linux-incus,incus-editor,darwin-lima,windows-wsl2}.sh devvm-list host-egress.sh host-firewall.sh lib/{clean,stats,host-vscode-settings}.py; do
    sudo install -m 0755 /usr/bin/false "$installed/$name"
  done
  install_release
  check_cli_binary "upgrade from the legacy layout"
  install_release
  check_cli_binary "piped reinstall"

  # Previously saved scripts look up latest again and expect the archive
  # verifier entry point. Exercise both published scripts across the matrix.
  (
    previous=v1.5.0
    digest=3125e6c6f23df169ac33db52b575ab33b8e156cc2f1360dbcc36a5813b101239
    if [[ $arch == arm64 ]]; then
      previous=v1.4.0
      digest=4526a1f2f95a232f83f63fa88c1a6ef7956fb503fa157d0576fd00bc0c4dcf3e
    fi
    curl -fsSL --retry 3 --proto '=https' --proto-redir '=https' -o saved.sh \
      "https://github.com/kurtb/safeclaude/releases/download/$previous/install.sh"
    echo "$digest  saved.sh" | sha256sum -c -
    mkdir "$work/legacy"
    ln -s "$ci/../test/release-curl.sh" "$work/legacy/curl"
    ln -s "$ci/../test/release-provenance.sh" "$work/legacy/git"
    ln -s "$ci/../test/release-provenance.sh" "$work/legacy/gh"
    echo "https://github.com/kurtb/safeclaude/releases/tag/$tag" > "$work/latest"
    printf '%s\trefs/tags/%s\n' "$commit" "$tag" >refs
    { echo "$commit"; sha256sum devvm.tar.gz devvm-release-linux-{amd64,arm64}; } >release-provenance.json
    PATH="$work/legacy:$PATH" TMPDIR="$work/tmp" bash saved.sh
    check_staging
  )
  check_cli_binary "saved release installer"
  # Keep the runner's Python dependencies intact while making the previous
  # installer's python3-apt preflight unusable for the current release.
  sudo unshare --mount --propagation private bash -eu <<'REINSTALL'
mount --bind /usr/bin/false /usr/bin/python3
if /usr/bin/python3 -IB -c 'import apt'; then exit 1; fi
./devvm/install-host.sh --check
./devvm/install-host.sh --skip-packages
# No project VM exists on the installer runner. Check the real host preflight
# and require doctor to report the missing guest.
status=0
devvm doctor --name installer-check >doctor.log 2>&1 || status=$?
cat doctor.log
test "$status" = 1
grep -Fxq 'OK    standalone dnsmasq absent, or inactive and (disabled or masked)' doctor.log
grep -Fq 'FAIL  could not read the network for devvm-installer-check-' doctor.log
REINSTALL
  check_cli_binary "release reinstall without Python"
fi
