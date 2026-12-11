#!/usr/bin/env bash
# Exercise the release gate offline. The stub checks the exact scan target,
# poll identity and findings filters before returning a fixture for each call.
set -euo pipefail
ci=$(cd "$(dirname "$0")" && pwd)
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
export GITHUB_SHA=0123456789012345678901234567890123456789
export GITHUB_REPOSITORY=example/test DEVIN_ORG_ID=org-example DEVIN_API_KEY=fixture
export PATH="$tmp:$PATH"
cat > "$tmp/curl" <<'STUB'
#!/usr/bin/env bash
set -eu
touch "${0%/*}/requested"
read -r header
[[ $header == "Authorization: Bearer fixture" ]]
api="https://api.devin.ai/v3/organizations/org-example/code-scans"
case "${!#}" in
  "$api")
    while [[ $1 != --json ]]; do shift; done
    jq -e --arg sha "$GITHUB_SHA" --arg repo "$GITHUB_REPOSITORY" \
      '. == {repo_name:$repo, commit_sha:$sha, scan_type:"security", interactive:false}' <<< "$2" >/dev/null
    echo '{"scan_id":"scan-example"}' ;;
  "$api/scan-example")
    status=$STATUS
    if [[ -n ${POLL_ONCE:-} && ! -e $POLL_ONCE ]]; then
      status=running
      touch "$POLL_ONCE"
    fi
    jq -n --arg status "$status" --arg id "$POLL_ID" --arg type "${SCAN_TYPE:-security}" \
      '{status:$status,scan_id:$id,repo_name:"example/test",scan_type:$type}' ;;
  "$api/findings")
    [[ " $* " == *" --get --data-urlencode scan_id=scan-example --data-urlencode status=open --data-urlencode first=1 "* ]]
    printf '%s' "$PAGE" ;;
  *) exit 1 ;;
esac
STUB
printf '#!/bin/sh\nexit 0\n' > "$tmp/sleep"
chmod +x "$tmp/curl" "$tmp/sleep"

export STATUS=completed POLL_ID=scan-example PAGE='{"items":[],"total":null}'
bash "$ci/release-scan.sh" >/dev/null
POLL_ONCE="$tmp/polled" bash "$ci/release-scan.sh" >/dev/null
[[ -e $tmp/polled ]]
blocked() {
  if "$@" bash "$ci/release-scan.sh" >/dev/null 2>&1; then
    echo "Release unexpectedly permitted: $*" >&2
    exit 1
  fi
}
for page in '' '{}' '{"items":null}' '{"items":[{}]}' '{"items":[],"total":1}' \
    '{"items":[],"has_next_page":true}' '{"items":[],"end_cursor":"next"}'; do
  blocked env PAGE="$page"
done
for status in failed cancelled awaiting_user_input unknown; do
  blocked env STATUS="$status"
done
blocked env POLL_ID=scan-other
blocked env SCAN_TYPE=performance
rm "$tmp/requested"
blocked env -u DEVIN_API_KEY
blocked env -u DEVIN_ORG_ID
blocked env DEVIN_ORG_ID=invalid
[[ ! -e $tmp/requested ]]

# Advance Bash's clock after the first running response without waiting in CI.
if POLL_ONCE="$tmp/timeout" bash -c 'sleep() { SECONDS=10500; }; source "$1"' \
    bash "$ci/release-scan.sh" >"$tmp/log" 2>&1; then
  echo "Release unexpectedly permitted after timeout" >&2
  exit 1
fi
grep -q 'Release stopped after 175 minutes' "$tmp/log"
echo "Release scan gate tests passed."
