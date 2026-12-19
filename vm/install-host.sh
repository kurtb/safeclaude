#!/usr/bin/env bash
# Only a checkout needs argument and privilege checks before building Go.
set -euo pipefail
src="$(CDPATH='' cd -P -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
bundle="$src/.release-bundle"
if [[ ! -f "$bundle" ]]; then
  if [[ -e "$bundle" || -L "$bundle" || -d "$src/bin/linux-amd64" || -d "$src/bin/linux-arm64" ]]; then
    echo "missing or invalid release marker: $bundle" >&2; exit 1
  fi
  bundle=''
  case "$#:${1-}" in
    1:--check)
      [[ -x /usr/bin/python3 ]] || { echo "FAIL python3: sudo apt install python3-apt" >&2; exit 1; }
      echo "Checking installed packages against local APT indexes (run sudo apt update first)."
      exec /usr/bin/python3 -IB "$src/host/check-packages.py" ;;
    0:|1:--skip-packages) (( EUID == 0 )) || { echo "run as root: sudo $0" >&2; exit 1; } ;;
    *) echo "usage: $0 [--check | --skip-packages]" >&2; exit 2 ;;
  esac
fi

arch=$(dpkg --print-architecture) ||
  { echo "cannot determine the release architecture: dpkg --print-architecture failed" >&2; exit 1; }
case "$arch" in amd64|arm64) ;; *) echo "SafeClaude supports only amd64 and arm64 hosts" >&2; exit 1 ;; esac
if [[ -n "$bundle" ]]; then
  cli="$src/bin/linux-$arch/devvm"
  [[ -f "$cli" && -x "$cli" ]] || { echo "missing release binary: $cli" >&2; exit 1; }
  exec "$cli" __install-host "$src" "$0" "$@"
fi

command -v go >/dev/null ||
  { echo "Checkout installs require the Go version in vm/go.mod on PATH; verified release installs do not need Go." >&2; exit 1; }
bin=$(mktemp -d)
trap 'rm -rf -- "$bin"' EXIT
GOTOOLCHAIN=local GOWORK=off GOFLAGS='' CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
  go build -C "$src" -trimpath -buildvcs=false -mod=readonly -o "$bin/" ./cmd/...
"$bin/devvm" __install-host "$src" "$0" "$@"
