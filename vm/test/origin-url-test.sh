#!/usr/bin/env bash
# Exercise the installed CLI with a local Git repository and a running
# guest simulated at the Incus boundary. Never apply real host policy.
set -euo pipefail
host=${1:?expected installed CLI}
fixture=$(mktemp -d)
trap 'rm -rf -- "$fixture"' EXIT
git init -q "$fixture/project"
cd "$fixture/project"
hash=$(printf '%s' "$PWD" | sha1sum)
export TEST_VM="devvm-project-${hash:0:8}" TEST_NET="dvmp-${hash:0:8}"
export TEST_ARGS="$fixture/argv" TEST_CLONES="$fixture/clones"
cat > "$fixture/sudo" <<'STUB'
#!/bin/sh
printf '%s\n' "$@" >> "$TEST_ARGS"
test "$*" = "/usr/local/lib/devvm/devvm-host-network apply"
STUB
cat > "$fixture/incus" <<'STUB'
#!/bin/sh
printf '%s\n' "$@" >> "$TEST_ARGS"
case "$*" in
  'network show '*|'network set '*|"info $TEST_VM") ;;
  "network get $TEST_NET user.devvm.owner") echo "$TEST_VM" ;;
  "config device get $TEST_VM eth0 network") echo "$TEST_NET" ;;
  "list $TEST_VM --format json")
    printf '[{"name":"%s","status":"Running","expanded_config":{},"expanded_devices":{"eth0":{"type":"nic","network":"%s"},"root":{"type":"disk","path":"/","pool":"default"}}}]\n' "$TEST_VM" "$TEST_NET" ;;
  "exec $TEST_VM -- true"|"exec $TEST_VM -- su - dev") ;;
  "exec $TEST_VM -- id -"[ug]" dev") echo 1000 ;;
  "exec $TEST_VM -- test -d "*) exit 1 ;;
  "exec $TEST_VM "*'-- mkdir -p /home/dev/workspace') ;;
  "exec $TEST_VM "*'-- git clone -- '*)
    while [ "$1" != git ]; do shift; done
    test "$#" = 5 && test "$2" = clone && test "$3" = -- || exit 99
    printf '%s\n' "$4" >> "$TEST_CLONES" ;;
  *) exit 99 ;;
esac
STUB
chmod +x "$fixture/incus" "$fixture/sudo"

# Origin, expected clone URL or reason for no clone, credential warning.
cases=(
  'https://alice:dummy-secret@example.invalid/acme/app.git|https://example.invalid/acme/app.git|warn'
  'https://dummy-secret@example.invalid/acme/app.git|https://example.invalid/acme/app.git|warn'
  'HTTP://alice:dummy-secret@example.invalid/app.git|skip|warn'
  'https://alice:dummy@secret@example.invalid:8443/app.git|https://example.invalid:8443/app.git|warn'
  'https://alice:dummy-secret@example.invalid|https://example.invalid|warn'
  'https://alice:dummy-secret@example.invalid?x=1|reject|warn'
  'ssh://alice:dummy-secret@example.invalid/app.git|skip|warn'
  'ssh://git@example.invalid/acme/app.git|skip|quiet'
  'https://alice:dummy-secret@example.invalid?q=@other.invalid/app.git|https://example.invalid?q=@other.invalid/app.git|warn'
  'https://example.invalid/acme/app.git|https://example.invalid/acme/app.git|quiet'
  'https://example.invalid/acme/app@v1.git|reject|quiet'
  'git@example.invalid:acme/app.git|skip|quiet'
  '|empty|quiet'
)
for entry in "${cases[@]}"; do
  IFS='|' read -r origin want warn <<<"$entry"
  git remote remove origin 2>/dev/null || true
  if [[ -n $origin ]]; then git remote add origin "$origin"; fi
  : > "$TEST_ARGS"
  : > "$TEST_CLONES"
  status=0
  PATH="$fixture:$PATH" timeout 10 "$host" up </dev/null >out 2>err || status=$?
  if grep -Fq -e dummy -e secret -e alice "$TEST_ARGS" out err; then
    echo "Origin credentials reached a command or diagnostic" >&2
    exit 1
  fi
  if grep -Fq 'removed credentials from the origin URL' err; then
    test "$warn" = warn
  else
    test "$warn" = quiet
  fi
  expected=0
  if [[ $want == reject ]]; then expected=1; fi
  if [[ $status != "$expected" ]]; then
    echo "Expected exit $expected for $want, got $status" >&2
    cat err >&2
    exit 1
  fi
  case $want in
    empty) grep -Fq 'starting empty workspace' out ;;
    skip) grep -Fq 'skipping clone' err ;;
    reject) grep -Fq 'refusing odd repo dir name' err ;;
    https://*) printf '%s\n' "$want" | cmp - "$TEST_CLONES"; continue ;;
  esac
  if grep -Fxq clone "$TEST_ARGS"; then
    echo "Unexpected clone for $want" >&2
    exit 1
  fi
done
echo "Installed origin URL tests passed"
