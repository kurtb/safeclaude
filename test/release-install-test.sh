#!/usr/bin/env bash
# Run as root in the isolated test namespace.
set -euo pipefail
test_dir=$(cd "$(dirname "$0")" && pwd)
template="$test_dir/../vm/install.sh"
verifier_bin=${1:?usage: release-install-test.sh PATH_TO_NATIVE_VERIFIER}
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export fixture
cd "$fixture"
mkdir bin devvm v9.0.0 v9.0.1
ln -s "$test_dir/release-curl.sh" bin/curl
export PATH="$fixture/bin:$PATH"

# Simulate each CPU with a distinguishable executable in place of the Go CLI.
printf '#!/bin/bash\necho "$TEST_PLATFORM"\n' >bin/uname
chmod +x bin/uname
substitutions=(-e 's/@TAG@/v9.0.1/g')
for arch in amd64 arm64; do
  binary="v9.0.1/devvm-release-linux-$arch"
  printf '#!/bin/bash\necho "%s $*" >> "$fixture/installed"\n' "$arch" >"$binary"
  digest=$(sha256sum "$binary")
  size=$(stat -c %s "$binary")
  substitutions+=(-e "s/@${arch^^}_SHA@/${digest%% *}/g" -e "s/@${arch^^}_SIZE@/$size/g")
done
sed "${substitutions[@]}" "$template" >install.sh
touch expected installed
expect_failure() {
  local reason=$1
  shift
  if "$@" >output 2>&1 || ! grep -F "$reason" output; then
    echo "Expected install failure: $reason" >&2
    cat output >&2
    exit 1
  fi
  cmp expected installed
}
export TEST_PLATFORM='Linux x86_64'
expect_failure 'published release' bash "$template"
expect_failure 'usage:' bash install.sh --invalid
TEST_PLATFORM='Linux riscv64' expect_failure 'requires Linux' bash install.sh
TEST_PLATFORM='Darwin arm64' expect_failure 'requires Linux' bash install.sh
sed '$d' install.sh | bash
if head -c -2 install.sh | bash 2>output; then exit 1; fi
test ! -e downloads
cmp expected installed
TEST_DOWNLOAD=corrupt expect_failure 'checksum verification failed' bash install.sh
bash <install.sh
TEST_PLATFORM='Linux aarch64' bash <install.sh
printf '%s\n' 'amd64 install' 'arm64 install' >expected
cmp expected installed
rm bin/uname

# Previously saved installers still invoke the archive verifier directly.
ln -s "$test_dir/release-provenance.sh" bin/gh
cp "$verifier_bin" devvm-release
commit=$(printf '%040d' 42)
digest=$(sha256sum devvm-release)
legacy() {
  ./devvm-release "$1" "$commit" "${digest%% *}"
}
for version in v9.0.0 v9.0.1; do
  printf '#!/bin/sh\necho %s >> "%s/installed"\n' "$version" "$fixture" >devvm/install-host.sh
  chmod +x devvm/install-host.sh
  tar -czf "$version/devvm.tar.gz" devvm
  (
    cd "$version"
    sha256sum devvm.tar.gz >devvm.tar.gz.sha256
    { echo "$commit"; cat devvm.tar.gz.sha256; } >release-provenance.json
  )
  GH_TOKEN=test GITHUB_TOKEN=test GH_ENTERPRISE_TOKEN=test GITHUB_ENTERPRISE_TOKEN=test \
    GH_CONFIG_DIR=/unused GH_PROMPT_DISABLED=0 legacy "$version"
done
legacy v9.0.1
printf '%s\n' v9.0.0 v9.0.1 v9.0.1 >>expected
cmp expected installed
expect_failure 'a newer release (v9.0.1) was installed' legacy v9.0.0
mv v9.0.1/release-provenance.json original-bundle
expect_failure 'could not download SafeClaude v9.0.1 release provenance' legacy v9.0.1
mv original-bundle v9.0.1/release-provenance.json
TEST_CHANGE_AFTER_VERIFY=devvm.tar.gz expect_failure 'staged release archive checksum verification failed' legacy v9.0.1
echo bad >>v9.0.1/devvm.tar.gz
expect_failure 'archive checksum verification failed' legacy v9.0.1
(cd v9.0.1 && sha256sum devvm.tar.gz >devvm.tar.gz.sha256)
expect_failure 'archive provenance verification failed' legacy v9.0.1
rm v9.0.1/devvm.tar.gz.sha256
expect_failure 'devvm.tar.gz.sha256' legacy v9.0.1
