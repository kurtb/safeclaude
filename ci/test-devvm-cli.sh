#!/usr/bin/env bash
# Compare the Bash reference with the native CLI without Incus or root access.
set -euo pipefail
ref=${1:?expected Bash CLI}
bin=${2:?expected Go CLI}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/drivers" "$work/project" "$work/bin"
cp "$ref" "$work/devvm.sh"
cp "$bin" "$work/devvm-go"
cat >"$work/drivers/linux-incus.sh" <<'DRIVER'
#!/bin/sh
printf '<%s>\n' "$@" >>"$DEVVM_TEST_TRACE"
printf 'driver stdout: %s\n' "$1"
printf 'driver stderr: %s\n' "$1" >&2
exit "${DEVVM_TEST_DRIVER_STATUS:-0}"
DRIVER
cat >"$work/bin/git" <<'GIT'
#!/bin/sh
test "$1" = -C && test "$2" = "$PWD" &&
  test "$3" = remote && test "$4" = get-url && test "$5" = origin || exit 88
test -n "${DEVVM_TEST_ORIGIN:-}" || exit 1
printf '%s\n' "$DEVVM_TEST_ORIGIN"
GIT
cat >"$work/bin/sudo" <<'SUDO'
#!/bin/sh
printf 'sudo <%s>\n' "$@" >>"$DEVVM_TEST_TRACE"
exit 90
SUDO
chmod +x "$work"/{devvm.sh,devvm-go,drivers/linux-incus.sh,bin/git,bin/sudo}
export PATH="$work/bin:$PATH"
export DEVVM_INSTALL_DIR="$work"
echo 'example.com' >"$work/allowlist.conf"
cd "$work/project"

capture() {
  local cli=$1 side=$2 status=0
  shift 2
  : >"$work/$side.trace"
  DEVVM_TEST_TRACE="$work/$side.trace" "$work/$cli" "$@" \
    >"$work/$side.out" 2>"$work/$side.err" || status=$?
  printf '%s\n' "$status" >"$work/$side.status"
}
compare() {
  capture devvm.sh ref "$@"
  capture devvm-go go "$@"
  for part in out err status trace; do
    if ! diff -u "$work/ref.$part" "$work/go.$part"; then
      printf 'devvm differs for:' >&2
      printf ' %q' "$@" >&2
      printf '\n' >&2
      exit 1
    fi
  done
}

compare help
compare --help
compare
DEVVM_TEST_ORIGIN=https://operator:dummy@example.invalid/project compare up --name "Mixed Case! 42"
DEVVM_TEST_ORIGIN=git@example.invalid:owner/repo compare --name "123" up
for verb in shell stop rm ssh-config upgrade doctor stats rebuild-image; do
  compare "$verb"
done
compare snapshot release.1 --name "Named Project"
compare restore release.1
compare restore -latest
compare clean
compare clean --yes
compare clean --name name
compare cp push "file with spaces" "/guest/path with spaces"
compare cp pull "/guest/file" "host file"
compare allow --help
compare allow --refresh
compare allow --refresh unexpected
compare allow --rm
compare allow --rm example.com
compare allow HTTPS://EXAMPLE.COM/some/path
compare allow '*.example.com'
compare allow example.com:443
compare --name
compare --name one shell --name two
compare unknown
DEVVM_TEST_DRIVER_STATUS=42 compare shell
DEVVM_TEST_DRIVER_STATUS=42 compare up
DEVVM_TEST_DRIVER_STATUS=42 compare allow --refresh
DEVVM_TEST_DRIVER_STATUS=42 compare allow example.com

ln -s "$work/bin/git" .
PATH=".:$PATH" GODEBUG=execerrdot=1 capture devvm-go relative-git up
test "$(<"$work/relative-git.status")" = 126
grep -Fq 'use an absolute Git directory in PATH' "$work/relative-git.err"
test ! -s "$work/relative-git.trace"
echo 'Go and Bash devvm front-door parity checks passed'
