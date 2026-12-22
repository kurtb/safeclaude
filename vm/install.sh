#!/usr/bin/env bash
# Run as your normal user. Each published copy installs its own release.
# Fetch a fresh copy from releases/latest/download/install.sh to upgrade.
# The pipe trusts GitHub over HTTPS for this script and its pinned hashes.
# To authenticate the build before running Bash, follow the manual steps at
# https://github.com/kurtb/safeclaude#verify-a-release
#
# Keep the only call at EOF so an incomplete pipe cannot start an install.
main() (
  set -euo pipefail
  unset CDPATH
  [[ $# == 0 ]] || { echo "usage: bash install.sh" >&2; exit 2; }
  local tag='@TAG@' arch digest size
  case $(uname -sm) in
    'Linux x86_64') arch=amd64; digest='@AMD64_SHA@'; size='@AMD64_SIZE@' ;;
    'Linux aarch64') arch=arm64; digest='@ARM64_SHA@'; size='@ARM64_SIZE@' ;;
    *) echo "SafeClaude requires Linux on amd64 or arm64" >&2; exit 1 ;;
  esac
  if [[ ! $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ || ! $digest =~ ^[0-9a-f]{64}$ || ! $size =~ ^[1-9][0-9]*$ ]]; then
    echo "Use install.sh from a published release or vm/install-host.sh from a trusted checkout." >&2
    exit 1
  fi

  local work url
  work=$(mktemp -d "${TMPDIR:-/tmp}/devvm-release.XXXXXXXXXX")
  trap 'rm -rf -- "$work"' EXIT
  url="https://github.com/kurtb/safeclaude/releases/download/$tag/devvm-release-linux-$arch"
  echo "Downloading devvm for Linux $arch from SafeClaude $tag."
  if command -v curl >/dev/null; then
    curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https' \
      --connect-timeout 15 --max-time 180 --retry 3 --output "$work/devvm" "$url"
  elif command -v wget >/dev/null; then
    wget --no-config --no-hsts --https-only --timeout=30 --tries=3 -O "$work/devvm" "$url"
  else
    echo "Install curl or wget to download SafeClaude." >&2
    exit 1
  fi
  if ! (cd -- "$work" && sha256sum --check --status <<<"$digest  devvm"); then
    echo "SafeClaude $tag binary checksum verification failed. Stopping before installation." >&2
    exit 1
  fi
  echo "The binary matches the SHA-256 pinned in this script."
  echo "This check trusts the script from GitHub over HTTPS. To verify who built it, see"
  echo "https://github.com/kurtb/safeclaude/blob/$tag/README.md#verify-a-release"

  # Only the verified bytes cross the privilege boundary. Recheck a bounded
  # copy in a root-owned directory before executing it, even when already root.
  local -a elevate=()
  if (( EUID != 0 )); then
    if ! command -v sudo >/dev/null; then
      echo "Installing devvm requires administrator access. Install sudo and rerun this script." >&2
      exit 1
    fi
    echo "Requesting sudo to install devvm and host packages, including Incus, and configure the firewall and proxy."
    elevate=(sudo --)
  fi
  "${elevate[@]}" /bin/bash -c '
    set -euo pipefail
    export PATH=/usr/sbin:/usr/bin:/sbin:/bin
    stage=$(mktemp -d /var/lib/devvm-installer.XXXXXXXXXX)
    cleanup() { rm -rf -- "$stage"; }
    trap cleanup EXIT
    cd "$stage"
    head -c "$2" > devvm
    sha256sum --check --status <<<"$1  devvm" || {
      echo "Staged SafeClaude binary checksum verification failed." >&2
      exit 1
    }
    chmod 0700 devvm
    echo "The root-owned copy passed the second checksum check. Starting devvm install."
    ./devvm install </dev/null
  ' devvm-install "$digest" "$size" < "$work/devvm"
)
(main "$@")
