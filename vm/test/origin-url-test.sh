#!/usr/bin/env bash
# `devvm up` must pass the driver an origin URL without userinfo. Uses dummy
# values and a recording stub driver. No root, Incus or network.
set -euo pipefail
vm="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
fixture="$(mktemp -d)"
trap 'rm -rf -- "$fixture"' EXIT

cat > "$fixture/driver" <<'SH2'
#!/usr/bin/env bash
printf '%s\n' "$@" >> "$DEVVM_TEST_ARGS"
SH2
chmod +x "$fixture/driver"
export DEVVM_TEST_ARGS="$fixture/args"
# shellcheck source=legacy-devvm.sh
. "$vm/test/legacy-devvm.sh"
_devvm_driver() { echo "$fixture/driver"; }

git init -q "$fixture/project"
cd "$fixture/project"

# origin | URL the driver must receive | whether devvm warns
cases=(
  'https://alice:dummy-secret@example.invalid/acme/app.git|https://example.invalid/acme/app.git|warn'
  'https://dummy-secret@example.invalid/acme/app.git|https://example.invalid/acme/app.git|warn'
  'HTTP://alice:dummy-secret@example.invalid/app.git|HTTP://example.invalid/app.git|warn'
  'https://alice:dummy@secret@example.invalid:8443/app.git|https://example.invalid:8443/app.git|warn'
  'https://alice:dummy-secret@example.invalid|https://example.invalid|warn'
  'https://alice:dummy-secret@example.invalid?x=1|https://example.invalid?x=1|warn'
  'ssh://alice:dummy-secret@example.invalid/app.git|ssh://example.invalid/app.git|warn'
  'ssh://git@example.invalid/acme/app.git|ssh://git@example.invalid/acme/app.git|quiet'
  'https://alice:dummy-secret@example.invalid?q=@other.invalid/app.git|https://example.invalid?q=@other.invalid/app.git|warn'
  'https://example.invalid/acme/app.git|https://example.invalid/acme/app.git|quiet'
  'https://example.invalid/acme/app@v1.git|https://example.invalid/acme/app@v1.git|quiet'
  'git@example.invalid:acme/app.git|git@example.invalid:acme/app.git|quiet'
)
for case in "${cases[@]}"; do
  IFS='|' read -r origin want warn <<<"$case"
  git remote remove origin 2>/dev/null || true
  git remote add origin "$origin"
  : > "$DEVVM_TEST_ARGS"
  devvm up 2> "$fixture/stderr"
  got="$(sed -n 3p "$DEVVM_TEST_ARGS")"
  [[ $(sed -n 1p "$DEVVM_TEST_ARGS") == ensure && $got == "$want" ]] \
    || { echo "origin $origin: driver got '$got', want '$want'" >&2; exit 1; }
  if grep -Fq -e dummy -e secret "$DEVVM_TEST_ARGS" "$fixture/stderr"; then
    echo "origin $origin: credential reached the driver or the warning" >&2; exit 1
  fi
  if grep -Fq 'removed credentials from the origin URL' "$fixture/stderr"; then
    [[ $warn == warn ]] || { echo "origin $origin: unexpected warning" >&2; exit 1; }
  else
    [[ $warn == quiet ]] || { echo "origin $origin: missing warning" >&2; exit 1; }
  fi
done

git remote remove origin
: > "$DEVVM_TEST_ARGS"
devvm up 2> "$fixture/stderr"
[[ $(sed -n 1p "$DEVVM_TEST_ARGS") == ensure && -z $(sed -n 3p "$DEVVM_TEST_ARGS") ]]
[[ ! -s $fixture/stderr ]]
echo "origin URL tests passed"
