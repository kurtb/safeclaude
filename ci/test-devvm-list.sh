#!/usr/bin/env bash
set -euo pipefail
candidate=${1:?expected candidate CLI}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cat > "$work/incus" <<'INCUS'
#!/bin/sh
[ "$#" = 7 ] && [ "$1" = list ] && [ "$2" = devvm- ] &&
  [ "$3" = type=virtual-machine ] && [ "$4" = -c ] && [ "$5" = ns ] &&
  [ "$6" = --format ] && [ "$7" = compact ] || exit 99
IFS= read -r line && [ "$line" = "list input" ] || exit 98
if [ "$INCUS_TEST_STATUS" = 0 ]; then
  printf '%s\n' 'NAME STATUS' 'devvm-test-abcd1234 RUNNING'
else
  echo 'could not reach Incus' >&2
fi
exit "$INCUS_TEST_STATUS"
INCUS
chmod +x "$work/incus"
check_list() {
  local search_path=$1 status=$2 rc=0
  PATH="$search_path" INCUS_TEST_STATUS=$status "$candidate" list --name test \
    <<<"list input" > "$work/out" 2> "$work/err" || rc=$?
  if [[ $rc != "$status" ]]; then
    printf '%s returned %d, expected %d\n' "$candidate" "$rc" "$status" >&2
    cat "$work/err" >&2
    exit 1
  fi
}
check_list "$work:$PATH" 0
printf '%s\n' 'NAME STATUS' 'devvm-test-abcd1234 RUNNING' | cmp - "$work/out"
test ! -s "$work/err"
check_list "$work:$PATH" 42
test ! -s "$work/out"
printf '%s\n' 'could not reach Incus' | cmp - "$work/err"

# Keep the launcher dependencies on PATH, but hide both real and fake Incus.
mkdir "$work/no-incus"
for tool in bash dirname; do
  ln -s "$(command -v "$tool")" "$work/no-incus/$tool"
done
check_list "$work/no-incus" 1
test ! -s "$work/out"
printf '%s\n' 'incus not installed' | cmp - "$work/err"
