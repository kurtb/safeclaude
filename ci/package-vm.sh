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
  rm -rf -- test drivers
  rm -f -- host/install-egress.sh
  touch .release-bundle
  # The archive may contain test scripts but the runtime is self-contained.
  if find . -path ./test -prune -o -name '*.py' -print | grep .; then
    echo "Python runtime dependency in release" >&2
    exit 1
  fi
  for arch in amd64 arm64; do
    mkdir -p "bin/linux-$arch"
    GOTOOLCHAIN=local GOWORK=off CGO_ENABLED=0 GOOS=linux GOARCH="$arch" \
      go build -trimpath -buildvcs=false -mod=readonly -ldflags="-s -w" \
        -o "bin/linux-$arch/devvm" ./cmd/devvm
    cp "bin/linux-$arch/devvm" "$dest/devvm-release-linux-$arch"
  done
)
mtime=$(git -C "$repo" show -s --format=%ct "$commit")
tar --sort=name --mtime="@$mtime" --owner=0 --group=0 --numeric-owner \
  -C "$stage" -czf "$dest/devvm.tar.gz" devvm
# Check the actual archive and both public verifier downloads before signing.
for arch in amd64 arm64; do
  tar -xOzf "$dest/devvm.tar.gz" "devvm/bin/linux-$arch/devvm" | cmp - "$dest/devvm-release-linux-$arch"
done
cp "$stage/devvm/install.sh" "$dest/install.sh"
chmod 0755 "$dest/install.sh"
(cd "$dest" && sha256sum devvm.tar.gz > devvm.tar.gz.sha256)
