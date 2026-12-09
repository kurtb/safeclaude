#!/usr/bin/env bash
# Offline checks of the devvm cp pull size cap against a stub incus. No VM,
# network or privileges are used; the stub reads fixture files under $tmp.
set -euo pipefail
vm=$(cd "$(dirname "$0")/.." && pwd)
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/bin" "$tmp/guest" "$tmp/out"
cat > "$tmp/bin/incus" <<'INCUS'
#!/usr/bin/env bash
set -eu
[[ $1 == exec && $2 == -T && $3 == devvm-cp-test && $4 == -- ]] || exit 2
case "$5" in
  sh) exit 0 ;;
  cat)
    [[ $6 == -- ]] || exit 2
    if [[ $7 == /endless ]]; then exec cat /dev/zero; fi
    exec cat -- "$DEVVM_TEST_GUEST$7" ;;
  *) exit 2 ;;
esac
INCUS
chmod +x "$tmp/bin/incus"
export PATH="$tmp/bin:$PATH" DEVVM_TEST_GUEST="$tmp/guest"
pull() { "$vm/drivers/incus-editor.sh" cp devvm-cp-test "$vm" pull "$@"; }
must_fail() { if "$@" 2>"$tmp/err"; then echo "unexpected success: $*" >&2; exit 1; fi; }
no_staging() {
  if compgen -G "$tmp/out/.devvm-pull.*" >/dev/null; then echo 'staging dir left behind' >&2; exit 1; fi
}
no_output() {
  [[ ! -e $1 && ! -L $1 ]] || { echo "host file left behind: $1" >&2; exit 1; }
  no_staging
}

head -c 16 /dev/urandom > "$tmp/guest/at-cap"
head -c 17 /dev/urandom > "$tmp/guest/over-cap"

DEVVM_CP_MAX=16 pull /at-cap "$tmp/out/at-cap"
cmp "$tmp/guest/at-cap" "$tmp/out/at-cap"
[ "$(stat -c %a "$tmp/out/at-cap")" = 600 ]
no_staging

DEVVM_CP_MAX=16 must_fail pull /over-cap "$tmp/out/over-cap"
grep -F 'larger than DEVVM_CP_MAX (16 bytes)' "$tmp/err" >/dev/null
no_output "$tmp/out/over-cap"

DEVVM_CP_MAX=4096 must_fail timeout 10 "$vm/drivers/incus-editor.sh" cp devvm-cp-test "$vm" \
  pull /endless "$tmp/out/endless"
grep -F 'larger than DEVVM_CP_MAX' "$tmp/err" >/dev/null
no_output "$tmp/out/endless"

must_fail pull /missing "$tmp/out/missing"
no_output "$tmp/out/missing"

for bad in 0 -1 1GiB ' 16' 0x10 1234567890123456789; do
  DEVVM_CP_MAX=$bad must_fail pull /at-cap "$tmp/out/bad"
  grep -F 'DEVVM_CP_MAX must be' "$tmp/err" >/dev/null
  no_output "$tmp/out/bad"
done

pull /over-cap "$tmp/out/default-cap"
cmp "$tmp/guest/over-cap" "$tmp/out/default-cap"
echo 'PASS: cp pull keeps files at the cap, refuses larger or endless input, leaves no partial file'
