#!/usr/bin/env bash
# Bootstrap the native installer from a verified release or trusted checkout.
set -euo pipefail
src="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
case "$#:${1-}" in
  1:--check) ;;
  0:|1:--skip-packages) [ "$EUID" = 0 ] || { echo "run as root: sudo $0" >&2; exit 1; } ;;
  *) echo "usage: $0 [--check | --skip-packages]" >&2; exit 2 ;;
esac

if [[ ${1-} == --check && ! -f "$src/.release-bundle" ]]; then
  [[ -x /usr/bin/python3 ]] || { echo "FAIL python3: sudo apt install python3-apt" >&2; exit 1; }
  echo "Checking installed packages against local APT indexes (run sudo apt update first)."
  exec /usr/bin/python3 -IB "$src/host/check-packages.py"
fi

if ! arch=$(dpkg --print-architecture); then
  echo "cannot determine the release architecture: dpkg --print-architecture failed" >&2
  exit 1
fi
case "$arch" in amd64|arm64) ;; *) echo "SafeClaude supports only amd64 and arm64 hosts" >&2; exit 1 ;; esac
if [[ -f "$src/.release-bundle" ]]; then
  bin="$src/bin/linux-$arch"
  [[ -f "$bin/devvm" && -x "$bin/devvm" ]] || { echo "missing release binary: $bin/devvm" >&2; exit 1; }
  exec "$bin/devvm" __install-host "$src" "$bin" "$@"
fi

command -v go >/dev/null ||
  { echo "Checkout installs require the Go version in vm/go.mod on PATH; verified release installs do not need Go." >&2; exit 1; }
bin=$(mktemp -d)
trap 'rm -rf -- "$bin"' EXIT
(
  cd "$src"
  GOTOOLCHAIN=local GOWORK=off GOFLAGS='' CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
    go build -trimpath -buildvcs=false -mod=readonly -o "$bin/" ./cmd/...
)
"$bin/devvm" __install-host "$src" "$bin" "$@"
