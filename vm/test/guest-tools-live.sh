#!/usr/bin/env bash
# Nightly test on the disposable VM created by incus-integration.sh.
set -euo pipefail
name=${1:?expected a disposable instance name}
as_dev() { incus exec "$name" -T -- su - dev -s /bin/bash -c "$1"; }
as_dev 'set -ex
  test "$(id -un)" = dev
  test "$HOME" = /home/dev
  test "$(command -v claude)" = "$HOME/.local/bin/claude"
  test -O "$HOME/.local/bin/claude"
  /usr/local/bin/devvm-guest check-login-tools
  /usr/local/bin/devvm-guest install-claude' | grep -Fx 'already installed'
as_dev 'mkdir -p ~/.claude; printf "%s\n" "{}" > ~/.claude/settings.json'
for run in 1 2; do
  echo "Guest tool installation, pass $run"
  as_dev 'DEVVM_KEEP_BYPASS_PROMPT=1 /usr/local/bin/devvm-guest tools'
  as_dev 'set -e
    for tool in zsh rg fzf jq tmux nvim delta shellcheck hadolint node npm bun mise claude codex gemini agent; do command -v "$tool"; done
    alias yolo-claude yolo-codex yolo-gemini yolo-cursor
    sudo -n true
    id -nG | tr " " "\n" | grep -Fx docker
    grep -Fx "{}" ~/.claude/settings.json
    node -e "process.exit(process.release.lts ? 0 : 1)"'
done
original=$(as_dev 'node --version')
major=22
[[ $original != v22.* ]] || major=24
as_dev "NODE_VERSION=$major /usr/local/bin/devvm-guest tools node"
[[ $(as_dev 'node --version') == v"$major".* ]]
as_dev "fnm exec --using '$original' node --version" | grep -Fx "$original"
