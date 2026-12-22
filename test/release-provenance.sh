#!/usr/bin/env bash
# Offline GitHub CLI for the archive verifier used by earlier installers.
set -euo pipefail
repo=kurtb/safeclaude
[[ $GH_CONFIG_DIR == "$PWD/gh" && $GH_PROMPT_DISABLED == 1 ]]
[[ ! -v GH_TOKEN && ! -v GITHUB_TOKEN && ! -v GH_ENTERPRISE_TOKEN && ! -v GITHUB_ENTERPRISE_TOKEN ]]
read -r commit < release-provenance.json
[[ $* == "attestation verify devvm.tar.gz --hostname github.com --bundle release-provenance.json --repo $repo --source-ref refs/heads/main --source-digest $commit --signer-workflow $repo/.github/workflows/release.yml --deny-self-hosted-runners" ]]
grep -Fxq -- "$(sha256sum devvm.tar.gz)" release-provenance.json
if [[ ${TEST_CHANGE_AFTER_VERIFY:-} == devvm.tar.gz ]]; then
  echo changed >>devvm.tar.gz
fi
