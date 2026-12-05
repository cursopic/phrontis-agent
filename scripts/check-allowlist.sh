#!/usr/bin/env bash
# Fails when the tree holds a file that is not an approved path in scripts/allowlist.txt (exact paths).
# Adding a line there publishes something new, so it needs approval first.
set -euo pipefail
cd "$(dirname "$0")/.."
files=$(git ls-files)
extra=$(grep -vxFf scripts/allowlist.txt <<<"$files" || [ $? -eq 1 ])
[ -z "$extra" ] || { printf 'FAIL: not in scripts/allowlist.txt:\n%s\n' "$extra" >&2; exit 1; }
