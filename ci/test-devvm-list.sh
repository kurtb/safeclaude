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
  local cli=$1 mode=$2 search_path=$3 status=$4 rc=0
  PATH="$search_path" INCUS_TEST_STATUS=$status "$cli" list --name test \
    > "$work/$mode.out" 2> "$work/$mode.err" || rc=$?
  if [[ $rc != "$status" ]]; then
    printf '%s returned %d, expected %d\n' "$cli" "$rc" "$status" >&2
    cat "$work/$mode.err" >&2
    exit 1
  fi
}
compare_list() {
  capture_list "$ref" ref "$1" "$2"
  capture_list "$candidate" candidate "$1" "$2"
  cmp "$work/ref.out" "$work/candidate.out"
  cmp "$work/ref.err" "$work/candidate.err"
}
for status in 0 42; do
  compare_list "$work:$PATH" "$status"
done

# Keep the launcher dependencies on PATH, but hide both real and fake Incus.
mkdir "$work/no-incus"
for tool in bash cut dirname grep sed sha1sum tr uname; do
  ln -s "$(command -v "$tool")" "$work/no-incus/$tool"
done
compare_list "$work/no-incus" 1
test ! -s "$work/candidate.out"
printf '%s\n' 'incus not installed' | cmp - "$work/candidate.err"
