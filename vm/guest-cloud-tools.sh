#!/bin/sh
# Compatibility entry point; all guest provisioning runs in the Go binary.
set -eu
if [ ! -x /usr/local/bin/devvm-guest ]; then
  echo 'Guest tooling is not installed. Run devvm upgrade from the project on the host.' >&2
  exit 1
fi
exec /usr/local/bin/devvm-guest cloud-tools "$@"
