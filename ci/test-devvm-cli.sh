#!/usr/bin/env bash
# Run the compiled entry points without Incus or root.
set -euo pipefail
host=${1:?expected host CLI}
guest=${2-}
adapter=${3-}
vm=$(cd "$(dirname "$0")/../vm" && pwd)
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/bin" "$work/project"
export PATH="$work/bin:$PATH" DEVVM_TEST_TRACE="$work/trace"
cat >"$work/bin/incus" <<'INCUS'
#!/bin/sh
printf '<%s>\n' "$@" >>"$DEVVM_TEST_TRACE"
if [ "$1" = stop ]; then exit 42; fi
case "$*" in
  *'-- sh -c test -f '*) exit 0 ;;
  *'-- cat -- /source') printf 'partial'; exec sleep 60 ;;
esac
exit 88
INCUS
chmod +x "$work/bin/incus"
cd "$work/project"

expect() {
  local want=$1 status=0
  shift
  "$@" >"$work/out" 2>"$work/err" || status=$?
  if [[ $want != "$status" ]]; then
    printf 'Expected exit %s, got %s: %s\n' "$want" "$status" "$*" >&2
    cat "$work/out" "$work/err" >&2
    exit 1
  fi
}
expect 0 "$host" --help
grep -Fq 'stats ' "$work/out"
# shellcheck disable=SC2016 # Expanded by the Bash process under test.
expect 0 bash -ec 'source "$1"; declare -F devvm; echo shell-still-running' _ "$vm/devvm.sh"
grep -Fxq devvm "$work/out"
grep -Fxq shell-still-running "$work/out"
expect 2 "$host" stats --name repo
grep -Fxq 'usage: devvm stats' "$work/err"
expect 2 "$host" stats unexpected
grep -Fxq 'usage: devvm stats' "$work/err"
expect 2 "$host" clean --name project
expect 2 "$host" clean --ye
expect 2 "$host" clean --yes --yes
expect 2 "$host" --name first shell --name second
expect 2 "$host" restore -latest
expect 1 "$host" cp /host /guest
grep -Fq 'usage: devvm cp push' "$work/err"
test ! -e "$work/trace"
expect 42 "$host" stop --name 'Mixed Case! 42'
hash=$(printf '%s' 'name:Mixed Case! 42' | sha1sum)
printf '<stop>\n<devvm-mixed-case-42-%s>\n' "${hash:0:8}" >"$work/expected"
cmp "$work/expected" "$work/trace"
if [[ -n $adapter ]]; then
  : > "$work/trace"
  expect 42 "$adapter" stop --name 'Mixed Case! 42'
  cmp "$work/expected" "$work/trace"
  : > "$work/trace"
  # shellcheck disable=SC2016 # The sourced function must return to this shell.
  expect 42 bash -c 'source "$1" || exit; shift; devvm "$@"; rc=$?; echo returned; exit "$rc"' _ "$adapter" stop --name 'Mixed Case! 42'
  grep -Fxq returned "$work/out"
  cmp "$work/expected" "$work/trace"
fi
: > "$work/trace"
ln -s "$host" "$work/alias"
expect 1 "$work/alias" stats
grep -Fxq '<project>' "$work/trace"
: > "$work/trace"
printf '#!/bin/sh\nexit 88\n' > git
chmod +x git
PATH=".:$PATH" GODEBUG=execerrdot=1 expect 126 "$host" up
grep -Fq 'use an absolute Git directory in PATH' "$work/err"
test ! -s "$work/trace"

python3 -B - "$host" <<'PY'
import pathlib
import signal
import subprocess
import sys
import time

with subprocess.Popen(
    [sys.argv[1], "cp", "pull", "/source", "destination"],
    stdout=subprocess.DEVNULL, stderr=subprocess.PIPE,
) as child:
    try:
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline:
            if any(p.stat().st_size > 0 for p in pathlib.Path(".").glob(".devvm-pull.*/file")):
                break
            assert child.poll() is None, child.stderr.read()
            time.sleep(0.01)
        else:
            raise AssertionError("copy did not reach the private staging file")
        child.send_signal(signal.SIGINT)
        assert child.wait(timeout=5) == 130, child.stderr.read()
        assert not list(pathlib.Path(".").glob(".devvm-pull.*"))
        assert not pathlib.Path("destination").exists()
    finally:
        if child.poll() is None:
            child.kill()
PY

if [[ -n $guest ]]; then
  expect 0 "$guest" --help
  grep -Fq 'doctor [DOMAIN ...]' "$work/out"
  expect 1 "$guest" doctor
  grep -Fq 'guest doctor requires at least one allowlisted domain' "$work/err"
fi
echo 'Native command dispatch checks passed'
