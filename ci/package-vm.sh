#!/usr/bin/env bash
# Build the release assets from the checked-out commit. Requires GNU tar.
set -euo pipefail
umask 022
dest=$(cd "${1:?usage: package-vm.sh OUTPUT_DIRECTORY}" && pwd)
repo=$(cd "$(dirname "$0")/.." && pwd)
commit=$(git -C "$repo" rev-parse HEAD)
stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
git -C "$repo" archive --prefix=devvm/ "$commit:vm" | tar -x -C "$stage"
(
  cd "$stage/devvm"
  rm -rf -- test
  rm -f -- drivers/{linux-incus,incus-editor}.sh lib/{doctor,guest-doctor,guest-editor-setup,host-egress,host-firewall}.sh \
    host/install-{egress,packages}.sh
  touch .release-bundle
  for arch in amd64 arm64; do
    mkdir -p "bin/linux-$arch"
    GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
      go build -trimpath -buildvcs=false -mod=readonly -o "bin/linux-$arch/" \
        ./cmd/devvm ./cmd/devvm-host-network ./cmd/devvm-guest
    GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
      go build -trimpath -buildvcs=false -mod=readonly -ldflags="-s -w" \
        -o "$dest/devvm-release-linux-$arch" ./cmd/devvm-release
  done
)
mtime=$(git -C "$repo" show -s --format=%ct "$commit")
tar --sort=name --mtime="@$mtime" --owner=0 --group=0 --numeric-owner \
  -C "$stage" -czf "$dest/devvm.tar.gz" devvm
cp "$stage/devvm/install.sh" "$dest/install.sh"
chmod 0755 "$dest/install.sh"
(cd "$dest" && sha256sum devvm.tar.gz > devvm.tar.gz.sha256)
