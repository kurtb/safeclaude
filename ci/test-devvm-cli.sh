#!/usr/bin/env bash
# Run the compiled entry points without Incus or root.
set -euo pipefail
host=${1:?expected host CLI}
guest=${2-}
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
mkdir "$work/bin" "$work/project"
export PATH="$work/bin:$PATH" DEVVM_TEST_TRACE="$work/trace"
cat >"$work/bin/incus" <<'INCUS'
#!/bin/sh
printf '<%s>\n' "$@" >>"$DEVVM_TEST_TRACE"
if [ "$1" = stop ]; then exit 42; fi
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
printf '<stop>\n<devvm-mixed-case-42-%s>\n' "${hash:0:8}" | cmp - "$work/trace"
: > "$work/trace"
printf '#!/bin/sh\nexit 88\n' > git
chmod +x git
PATH=".:$PATH" GODEBUG=execerrdot=1 expect 126 "$host" up
grep -Fq 'use an absolute Git directory in PATH' "$work/err"
test ! -s "$work/trace"

if [[ -n $guest ]]; then
  expect 0 "$guest" --help
  grep -Fq 'doctor [DOMAIN ...]' "$work/out"
  expect 1 "$guest" doctor
  grep -Fq 'guest doctor requires at least one allowlisted domain' "$work/err"
fi
echo 'Native command dispatch checks passed'
