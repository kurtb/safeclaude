#!/usr/bin/env bash
# Release asset. Keep the only entry point at EOF so an incomplete pipe cannot start an install.
# A fresh host has no trusted devvm binary. Resolve the release and authenticate
# the native verifier here; only then can Go take over the archive and install.

main() (
  set -euo pipefail
  [[ $# == 0 ]] || { echo "usage: bash install.sh" >&2; exit 2; }
  local gh_version min_gh=2.72.0
  if ! command -v git >/dev/null || ! gh_version=$(gh --version 2>/dev/null) ||
      [[ ! $gh_version =~ ^gh\ version\ ([0-9]+\.[0-9]+\.[0-9]+) ]] ||
      ! dpkg --compare-versions "${BASH_REMATCH[1]}" ge "$min_gh"; then
    echo "Install Git and GitHub CLI $min_gh or later (https://cli.github.com/) to verify the SafeClaude release. No GitHub sign-in is needed." >&2
    exit 1
  fi
  local work resolved tag arch verifier digest ref commit
  case $(uname -sm) in
    'Linux x86_64') arch=amd64 ;;
    'Linux aarch64') arch=arm64 ;;
    *) echo "SafeClaude requires Linux on amd64 or arm64" >&2; exit 1 ;;
  esac
  verifier=devvm-release-linux-$arch
  work=$(mktemp -d "${TMPDIR:-/tmp}/devvm-release.XXXXXXXXXX")
  trap 'rm -rf -- "$work"' EXIT
  cd "$work"

  local repo=kurtb/safeclaude
  local releases=https://github.com/$repo/releases
  local -a fetch=(curl --disable --fail --silent --show-error --location --proto '=https' --proto-redir '=https'
                  --connect-timeout 15 --max-time 180 --retry 3)
  resolved=$("${fetch[@]}" --head --output /dev/null --write-out '%{url_effective}' "$releases/latest")
  tag=${resolved#"$releases/tag/"}
  if [[ $resolved != "$releases/tag/$tag" || ! $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+$ ]]; then
    echo "Could not resolve the latest stable SafeClaude release: $resolved" >&2
    exit 1
  fi
  ref=refs/tags/$tag
  if ! commit=$(GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null GIT_TERMINAL_PROMPT=0 GIT_ALLOW_PROTOCOL=https \
        timeout 45s git ls-remote --exit-code "https://github.com/$repo.git" "$ref" "$ref^{}" |
        awk -v ref="$ref" '$2 == ref { tag = $1 } $2 == ref "^{}" { peeled = $1 }
                          END { print (peeled ? peeled : tag) }') ||
      [[ ! $commit =~ ^[a-f0-9]{40}$ ]]; then
    echo "Could not resolve the commit for SafeClaude $tag on GitHub." >&2
    exit 1
  fi
  if ! "${fetch[@]}" --output release-provenance.json "$releases/download/$tag/release-provenance.json"; then
    echo "Could not download SafeClaude $tag release provenance. Unsigned releases cannot be installed with this script." >&2
    exit 1
  fi
  "${fetch[@]}" --output "$verifier" "$releases/download/$tag/$verifier"
  digest=$(sha256sum "$verifier")
  if ! env -u GH_TOKEN -u GITHUB_TOKEN -u GH_ENTERPRISE_TOKEN -u GITHUB_ENTERPRISE_TOKEN \
      GH_CONFIG_DIR="$work/gh" GH_PROMPT_DISABLED=1 gh attestation verify "$verifier" --hostname github.com \
      --bundle release-provenance.json --repo "$repo" --source-ref refs/heads/main \
      --source-digest "$commit" --signer-workflow "$repo/.github/workflows/release.yml" \
      --deny-self-hosted-runners; then
    echo "SafeClaude $tag verifier provenance verification failed. No host changes were made." >&2
    exit 1
  fi

  printf '%s\n' "$digest" | sha256sum --check --status
  chmod 0700 "$verifier"
  "./$verifier" "$tag" "$commit" "${digest%% *}"
)
(main "$@")
