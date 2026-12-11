#!/usr/bin/env bash
# The Release workflow publishes GITHUB_SHA only after this check succeeds.
set -euo pipefail

: "${DEVIN_API_KEY:?Set the DEVIN_API_KEY Actions secret}"
: "${DEVIN_ORG_ID:?Set the DEVIN_ORG_ID Actions variable}"
: "${GITHUB_REPOSITORY:?}" "${GITHUB_SHA:?}"
[[ $DEVIN_ORG_ID =~ ^org-[a-zA-Z0-9-]+$ && $GITHUB_SHA =~ ^[a-f0-9]{40}$ ]]

api="https://api.devin.ai/v3/organizations/$DEVIN_ORG_ID/code-scans"
request() {
  curl --silent --show-error --fail --connect-timeout 15 --max-time 60 \
    --header @- "$@" <<< "Authorization: Bearer $DEVIN_API_KEY"
}

payload=$(jq -n --arg repo "$GITHUB_REPOSITORY" --arg sha "$GITHUB_SHA" \
  '{repo_name: $repo, commit_sha: $sha, scan_type: "security", interactive: false}')
# Retry reads only. Repeating the POST after a lost response could start two scans.
record=$(request --json "$payload" "$api")
scan=$(jq -er '.scan_id | select(type == "string" and test("^scan-[a-zA-Z0-9-]+$"))' <<< "$record")
echo "Devin Security scan for $GITHUB_SHA: https://app.devin.ai/code-scan/${scan#scan-}"

# Leave time to report the scan URL before the three-hour runner timeout.
while (( SECONDS < 175 * 60 )); do
  record=$(request --retry 3 --retry-max-time 60 "$api/$scan")
  if ! status=$(jq -er --arg id "$scan" --arg repo "$GITHUB_REPOSITORY" \
    'select(.scan_id == $id and .repo_name == $repo and .scan_type == "security") | .status' <<< "$record"); then
    echo "Release stopped. Could not verify scan identity or status. Check the scan link above." >&2
    exit 1
  fi
  case "$status" in
    completed) break ;;
    waiting|pending|running) sleep 30 ;;
    failed|cancelled) echo "Release stopped. Scan $status." >&2; exit 1 ;;
    *) echo "Unexpected scan status '$status'. Check the scan link above." >&2; exit 1 ;;
  esac
done
if [[ $status != completed ]]; then
  echo "Release stopped after 175 minutes waiting for the scan. Check the scan link above." >&2
  exit 1
fi

# One result is enough to block the release. The scan page has the full inventory.
findings=$(request --retry 3 --retry-max-time 60 --get --data-urlencode "scan_id=$scan" \
  --data-urlencode 'status=open' --data-urlencode 'first=1' "$api/findings")
# Reject malformed pages as well as findings. The API may omit total or send null.
if ! jq -se 'length == 1 and (.[0] | .items == [] and
    (.has_next_page == false or (has("has_next_page") | not)) and
    .end_cursor == null and (.total == null or .total == 0))' <<< "$findings" >/dev/null; then
  echo "Release stopped. Could not confirm zero open findings for $GITHUB_SHA. See the scan above." >&2
  exit 1
fi
echo "Scan completed with zero open findings for $GITHUB_SHA."
