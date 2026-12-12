#!/usr/bin/env bash
set -euo pipefail
ref=${1:?expected reference CLI}
candidate=${2:?expected candidate CLI}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cat > "$work/incus" <<'INCUS'
#!/bin/sh
[ "$#" = 7 ] && [ "$1" = list ] && [ "$2" = devvm- ] &&
  [ "$3" = type=virtual-machine ] && [ "$4" = -c ] && [ "$5" = ns ] &&
  [ "$6" = --format ] && [ "$7" = compact ] || exit 99
if [ "$INCUS_TEST_STATUS" = 0 ]; then
  printf '%s\n' 'NAME STATUS' 'devvm-test-abcd1234 RUNNING'
else
  echo 'could not reach Incus' >&2
fi
exit "$INCUS_TEST_STATUS"
INCUS
chmod +x "$work/incus"
capture_list() {
  local cli=$1 mode=$2 status=$3 rc=0
  PATH="$work:$PATH" INCUS_TEST_STATUS=$status "$cli" list --name test \
    > "$work/$mode.out" 2> "$work/$mode.err" || rc=$?
  if [[ $rc != "$status" ]]; then
    printf '%s returned %d, expected %d\n' "$cli" "$rc" "$status" >&2
    cat "$work/$mode.err" >&2
    exit 1
  fi
}
for status in 0 42; do
  capture_list "$ref" ref "$status"
  capture_list "$candidate" candidate "$status"
  cmp "$work/ref.out" "$work/candidate.out"
  cmp "$work/ref.err" "$work/candidate.err"
done
