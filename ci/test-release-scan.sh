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
    jq -n --arg status "$STATUS" --arg id "$POLL_ID" \
      '{status:$status,scan_id:$id,repo_name:"example/test",scan_type:"security"}' ;;
  "$api/findings")
    [[ " $* " == *" --get --data-urlencode scan_id=scan-example --data-urlencode status=open --data-urlencode first=1 "* ]]
    printf '%s' "$PAGE" ;;
  *) exit 1 ;;
esac
STUB
chmod +x "$tmp/curl"

export STATUS=completed POLL_ID=scan-example PAGE='{"items":[],"total":null}'
bash "$ci/release-scan.sh" >/dev/null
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
blocked env -u DEVIN_API_KEY
echo "Release scan gate tests passed."
