#!/usr/bin/env bash
# The release build pins both downloads here. Keep the only call at EOF so
# an incomplete pipe cannot start an installation.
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
  echo "Downloading SafeClaude $tag for linux/$arch"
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
    echo "SafeClaude $tag binary checksum verification failed." >&2
    exit 1
  fi

  # Only the verified bytes cross the privilege boundary. Recheck a bounded
  # copy in a root-owned directory before executing it, even when already root.
  local -a elevate=()
  if (( EUID != 0 )); then
    echo "Verified SHA-256. Requesting sudo to install host packages, devvm and network services."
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
    ./devvm install </dev/null
  ' devvm-install "$digest" "$size" < "$work/devvm"
)
(main "$@")
