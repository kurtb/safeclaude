#!/usr/bin/env bash
if [[ ${BASH_SOURCE[0]} == "$0" ]]; then
  exec /usr/local/lib/devvm/devvm "$@"
else
  devvm() { /usr/local/lib/devvm/devvm "$@"; }
fi
