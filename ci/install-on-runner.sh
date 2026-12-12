#!/usr/bin/env bash
# Exercise the release archive on a disposable GitHub-hosted Ubuntu runner.
set -euo pipefail
ci=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d "${RUNNER_TEMP:?}/devvm-XXXXXX")
trap 'rm -rf "$work"' EXIT
export fixture="$work"
tag=v1.4.0
commit=$(git -C "$ci" rev-parse HEAD)
mkdir "$work/bin" "$work/$tag"
ln -s "$ci/../vm/test/release-curl.sh" "$work/bin/curl"
ln -s "$ci/../vm/test/release-provenance.sh" "$work/bin/git"
ln -s "$ci/../vm/test/release-provenance.sh" "$work/bin/gh"
echo "https://github.com/kurtb/safeclaude/releases/tag/$tag" > "$work/latest"
cd "$work/$tag"
"$ci/package-vm.sh" "$PWD"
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
