#!/bin/sh
#
# Tear down worktree-local build, dependency, and test artifacts for carlos
# while preserving shared Go (GOMODCACHE / GOCACHE) and npm caches for sibling
# worktrees.

set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

# Remove worktree-local compiled binaries and build output directories at repo root.
rm -f -- "$ROOT/carlos" "$ROOT/carlos.exe"
rm -rf -- "$ROOT/dist" "$ROOT/build" "$ROOT/bin"

# Remove worktree-local web dependencies, build output, and coverage reports.
# Note: internal/web/dist is tracked in git for go:embed and is intentionally preserved.
rm -rf -- "$ROOT/web/node_modules" "$ROOT/web/dist" "$ROOT/web/coverage"

# Remove worktree-local Go test binaries and coverage/profile outputs.
rm -f -- "$ROOT/coverage.txt" "$ROOT/coverage.html"
find "$ROOT" \
	-path "$ROOT/.git" -prune -o \
	\( -type f -o -type l \) \( -name '*.out' -o -name '*.test' -o -name 'coverage.txt' -o -name 'coverage.html' \) \
	-exec rm -f -- {} +

printf 'carlos worktree teardown complete (shared Go and npm caches preserved).\n'
