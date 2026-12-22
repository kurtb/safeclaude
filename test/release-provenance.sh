#!/usr/bin/env bash
# Offline Git and attestation verification fixture. The fake bundle contains
# the signed commit followed by one sha256sum line per subject.
set -euo pipefail
if [[ ${0##*/} == gh && $* == --version ]]; then
  echo "gh version ${TEST_GH_VERSION:-2.72.0}"
  exit 0
fi
repo=kurtb/safeclaude
case "${0##*/}" in
  git)
    read -r latest < "${fixture:?}/latest"
    tag=${latest##*/}
    ref=refs/tags/$tag
    [[ $GIT_CONFIG_NOSYSTEM == 1 && $GIT_CONFIG_GLOBAL == /dev/null ]]
    [[ $GIT_TERMINAL_PROMPT == 0 && $GIT_ALLOW_PROTOCOL == https ]]
    [[ $* == "ls-remote --exit-code https://github.com/$repo.git $ref $ref^{}" ]]
    cat "$fixture/$tag/refs"
    ;;
  gh)
    [[ $GH_CONFIG_DIR == "$PWD/gh" && $GH_PROMPT_DISABLED == 1 ]]
    [[ ! -v GH_TOKEN && ! -v GITHUB_TOKEN && ! -v GH_ENTERPRISE_TOKEN && ! -v GITHUB_ENTERPRISE_TOKEN ]]
    read -r commit < release-provenance.json
    subject=$3
    case "$subject" in devvm.tar.gz|devvm-release-linux-amd64|devvm-release-linux-arm64) ;; *) exit 1 ;; esac
    [[ $* == "attestation verify $subject --hostname github.com --bundle release-provenance.json --repo $repo --source-ref refs/heads/main --source-digest $commit --signer-workflow $repo/.github/workflows/release.yml --deny-self-hosted-runners" ]]
    grep -Fxq -- "$(sha256sum "$subject")" release-provenance.json
    if [[ ${TEST_CHANGE_AFTER_VERIFY:-} == "$subject" ]]; then
      echo changed >>"$subject"
    fi
    ;;
  *) exit 1 ;;
esac
