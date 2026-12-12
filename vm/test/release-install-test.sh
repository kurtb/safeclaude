#!/usr/bin/env bash
# Called inside run.sh's isolated root mount and network namespaces.
set -euo pipefail
installer=$(cd "$(dirname "$0")/.." && pwd)/install.sh
fixture=$(mktemp -d)
trap 'rm -rf "$fixture"' EXIT
export fixture
cd "$fixture"
mkdir bin devvm
test_dir=$(dirname "$installer")/test
ln -s "$test_dir/release-curl.sh" bin/curl
ln -s "$test_dir/release-provenance.sh" bin/git
ln -s "$test_dir/release-provenance.sh" bin/gh
export PATH="$fixture/bin:$PATH"
base=https://github.com/kurtb/safeclaude/releases
for version in v1.2.0 v1.3.0 v1.4.0; do
  mkdir "$version"
  printf '#!/bin/sh\necho %s >> "%s/installed"\n' "$version" "$fixture" >devvm/install-host.sh
  chmod +x devvm/install-host.sh
  tar -czf "$version/devvm.tar.gz" devvm
  (cd "$version" && sha256sum devvm.tar.gz >devvm.tar.gz.sha256)
  ref=refs/tags/$version
  commit=$(printf '%s' "$version" | sha1sum)
  commit=${commit%% *}
  if [[ $version == v1.4.0 ]]; then
    printf '%040d\t%s\n' 99 "$ref" >"$version/refs"
    printf '%s\t%s^{}\n' "$commit" "$ref" >>"$version/refs"
  else
    printf '%s\t%s\n' "$commit" "$ref" >"$version/refs"
  fi
  if [[ $version != v1.2.0 ]]; then
    { printf '%s\n' "$commit"; cat "$version/devvm.tar.gz.sha256"; } >"$version/release-provenance.json"
  fi
done

expect_failure() {
  if "$installer" >output 2>&1 || ! grep -F "$1" output; then
    echo "Expected install failure: $1" >&2
    cat output >&2
    exit 1
  fi
  cmp expected installed
}

touch expected installed
echo "$base/tag/v1.2.0" >latest
expect_failure 'Unsigned releases cannot be installed'
for version in v1.3.0 v1.4.0; do
  echo "$base/tag/$version" >latest
  "$installer"
done
# The same saved installer applies the newest bundle and supports reinstallation.
bash < "$installer"
printf '%s\n' v1.3.0 v1.4.0 v1.4.0 >expected
cmp expected installed
# A truncated download cannot reach the entry point. An older concurrent
# download cannot replace a newer successful install.
sed '$d' "$installer" | bash
cmp expected installed

echo "$base/tag/v1.3.0" >latest
expect_failure 'A newer release (v1.4.0) was installed'
echo "$base/tag/v1.4.0" >latest
cp v1.4.0/refs original-refs
printf '%040d\trefs/tags/v1.4.0\n' 3 >v1.4.0/refs
expect_failure 'archive provenance verification failed'
printf 'invalid\trefs/tags/v1.4.0\n' >v1.4.0/refs
expect_failure 'Could not resolve the commit'
mv original-refs v1.4.0/refs
echo bad >>v1.4.0/devvm.tar.gz
expect_failure 'archive checksum verification failed'
(cd v1.4.0 && sha256sum devvm.tar.gz >devvm.tar.gz.sha256)
expect_failure 'archive provenance verification failed'
rm v1.4.0/devvm.tar.gz.sha256
expect_failure 'devvm.tar.gz.sha256'
echo "$base/tag/v1.4.0-rc.1" >latest
expect_failure 'Could not resolve the latest stable'
rm bin/gh
if PATH="$fixture/bin" /bin/bash "$installer" >output 2>&1; then exit 1; fi
grep -F 'Install Git and a current GitHub CLI' output
