#!/usr/bin/env bash
# Offline Git and attestation verification fixture. The fake bundle contains
# the signed commit and archive checksum on separate lines.
set -euo pipefail
repo=kurtb/safeclaude
read -r latest < "${fixture:?}/latest"
tag=${latest##*/}
ref=refs/tags/$tag
case "${0##*/}" in
  git)
    [[ $* == "ls-remote --exit-code https://github.com/$repo.git $ref $ref^{}" ]]
    cat "$fixture/$tag/refs"
    ;;
  gh)
    {
      read -r commit
      read -r checksum
    } < release-provenance.json
    [[ $* == "attestation verify devvm.tar.gz --hostname github.com --bundle release-provenance.json --repo $repo --source-ref refs/heads/main --source-digest $commit --signer-workflow $repo/.github/workflows/release.yml --deny-self-hosted-runners" ]]
    [[ $(sha256sum devvm.tar.gz) == "$checksum" ]]
    ;;
  *) exit 1 ;;
esac
