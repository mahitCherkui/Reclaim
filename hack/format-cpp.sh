#!/bin/sh
# Formats the C++ code, or with --check fails if it is not formatted. Runs in the dev image.
set -eu
cd "$(dirname "$0")/.."
mode="-i"
if [ "${1:-}" = "--check" ]; then
  mode="--dry-run -Werror"
fi
# shellcheck disable=SC2086
find cpp -name 'build*' -prune -o -type f -name '*.cc' -print -o -type f -name '*.h' -print | xargs clang-format $mode
