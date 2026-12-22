#!/bin/bash
# Offline GitHub release fixture for the bootstrap tests. The real host install
# gets the system PATH, so APT and package setup still use the real network.
set -eu
url=${!#}
base=https://github.com/kurtb/safeclaude/releases
if [[ $url == "$base/latest" ]]; then
  cat "${fixture:?}/latest"
  exit 0
fi
while [[ $1 != --output && $1 != -O ]]; do shift; done
[[ $url == "$base/download/"* ]] || exit 1
echo "$url" >> "${fixture:?}/downloads"
if [[ ${TEST_DOWNLOAD:-} == fail ]]; then exit 22; fi
cp "${fixture:?}/${url#"$base/download/"}" "$2"
if [[ ${TEST_DOWNLOAD:-} == corrupt ]]; then echo changed >> "$2"; fi
