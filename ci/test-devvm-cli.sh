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
  *'-- id -u dev') exit 1 ;;
  *'-T -- find '*) printf 'only repo\0'; exit 0 ;;
  *'--cwd /root/workspace/only repo -- bash -l')
    printf '%s\n' "$$"; cat; exit 17 ;;
  *'-- test -f /source -a ! -L /source') exit 0 ;;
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
if (( EUID != 0 )); then
  # Copy the CLI to user-controlled paths. Each privileged operation must
  # reject us before attempting any host or guest changes.
  for alias in devvm-host-network host-egress.sh host-firewall.sh; do
    cp "$host" "$work/$alias"
    args=()
    if [[ $alias == devvm-host-network ]]; then args=(apply); fi
    expect 1 "$work/$alias" "${args[@]}"
    grep -Fxq 'devvm-host-network must run as root' "$work/err"
  done
  for alias in verifier devvm-release devvm-release-linux-amd64 devvm-release-linux-arm64; do
    cp "$host" "$work/$alias"
    expect 1 "$work/$alias" __apply v1.4.0 "$(printf '%064d' 0)"
    grep -Fxq 'applying a release requires root' "$work/err"
  done
  cp "$host" "$work/devvm-guest"
  expect 1 "$work/devvm-guest" setup
  grep -Fxq 'run as root (in the VM): sudo devvm-guest setup' "$work/err"
  expect 1 "$work/devvm-guest" upgrade
  grep -Fxq 'guest upgrade requires root' "$work/err"
  expect 1 "$work/devvm-guest" sanitize-image
  grep -Fxq 'image sanitization requires root' "$work/err"
  expect 1 "$work/devvm-guest" editor-setup unused
  grep -Fxq 'run editor setup as root in the VM' "$work/err"
fi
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
mkdir -p "$work/other/project"
for dir in "$work/project" "$work/other/project"; do
  : > "$work/trace"
  (cd "$dir" && expect 42 "$host" stop)
  path_hash=$(printf '%s' "$dir" | sha1sum)
  printf '<stop>\n<devvm-project-%s>\n' "${path_hash:0:8}" | cmp - "$work/trace"
  : > "$work/trace"
  (cd "$dir" && expect 42 "$host" stop --name 'Mixed Case! 42')
  cmp "$work/expected" "$work/trace"
done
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
    [sys.argv[1], "shell", "--name", "bare"],
    stdin=subprocess.PIPE, stdout=subprocess.PIPE,
) as child:
    output, _ = child.communicate(b"terminal input", timeout=5)
    assert output == f"{child.pid}\nterminal input".encode(), output
    assert child.returncode == 17, child.returncode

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
  # The user helpers reject root before starting a download or update.
  if (( EUID != 0 )); then
    printf '#!/bin/sh\necho ready\nexec sleep 60\n' > "$work/bin/curl"
    chmod +x "$work/bin/curl"
    mkdir -p "$work/.local/bin"
    HOME="$work" TMPDIR="$work" python3 -B - "$guest" <<'END'
import os
import pathlib
import signal
import subprocess
import sys

for action in ("install-claude", "update-claude"):
    if action == "update-claude":
        home = pathlib.Path(os.environ["HOME"])
        (home / "bin/curl").replace(home / ".local/bin/claude")
    for sig in (signal.SIGINT, signal.SIGTERM):
        with subprocess.Popen([sys.argv[1], action], stdout=subprocess.PIPE,
                              stderr=subprocess.PIPE) as child:
            try:
                assert child.stdout.readline() == b"ready\n"
                child.send_signal(sig)
                assert child.wait(timeout=5) == 130, child.stderr.read()
                assert not list(pathlib.Path(os.environ["TMPDIR"]).glob("devvm-claude-*"))
            finally:
                if child.poll() is None:
                    child.kill()
END
  fi
fi
echo 'Native command dispatch checks passed'
