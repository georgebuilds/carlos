#!/bin/sh
#
# Bootstrap a git worktree for carlos.
#
# - Checks for Go and Node/npm on PATH (plus /usr/local/go/bin and $HOME/.local/bin).
# - Ensures shared Go cache directories (GOMODCACHE / GOCACHE) exist and warms
#   the shared module cache via `go mod download` when `go` is available (logs a
#   warning and continues without failing when `go` is absent).
# - Hydrates web/node_modules idempotently via the shared npm cache when `npm`
#   is available (skips reinstall when web/node_modules already matches
#   web/package-lock.json).

set -eu

ROOT="$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)"
cd "$ROOT"

append_path_dir() {
	dir="$1"
	if [ -n "$dir" ] && [ -d "$dir" ]; then
		case ":$PATH:" in
			*":$dir:"*) ;;
			*) PATH="$PATH:$dir" ;;
		esac
	fi
}

append_path_dir /usr/local/go/bin
if [ -n "${HOME:-}" ]; then
	append_path_dir "$HOME/.local/bin"
fi
export PATH

bootstrap_go() {
	if ! command -v go >/dev/null 2>&1; then
		cache_root="${XDG_CACHE_HOME:-${HOME:-/tmp}/.cache}"
		gocache_dir="${GOCACHE:-$cache_root/go-build}"
		gopath_dir="${GOPATH:-${HOME:-/tmp}/go}"
		gomodcache_dir="${GOMODCACHE:-$gopath_dir/pkg/mod}"

		if [ -n "$gocache_dir" ] && [ "$gocache_dir" != "off" ]; then
			mkdir -p "$gocache_dir"
		fi
		if [ -n "$gomodcache_dir" ] && [ "$gomodcache_dir" != "off" ]; then
			mkdir -p "$gomodcache_dir"
		fi

		printf 'warning: go toolchain not found (checked PATH, /usr/local/go/bin, %s/.local/bin); shared Go cache dirs prepared, skipping go mod download.\n' "${HOME:-~}" >&2
		return 0
	fi

	gomodcache_dir="${GOMODCACHE:-$(go env GOMODCACHE)}"
	gocache_dir="${GOCACHE:-$(go env GOCACHE)}"

	if [ -n "$gomodcache_dir" ] && [ "$gomodcache_dir" != "off" ]; then
		mkdir -p "$gomodcache_dir"
		export GOMODCACHE="$gomodcache_dir"
	fi

	if [ -n "$gocache_dir" ] && [ "$gocache_dir" != "off" ]; then
		mkdir -p "$gocache_dir"
		export GOCACHE="$gocache_dir"
	fi

	printf 'carlos worktree bootstrap: %s\n' "$(go version)"
	printf '  GOMODCACHE=%s\n' "${gomodcache_dir:-<default>}"
	printf '  GOCACHE=%s\n' "${gocache_dir:-<default>}"

	if [ -f "$ROOT/go.mod" ]; then
		go mod download
	fi
}

bootstrap_web() {
	web_dir="$ROOT/web"
	if [ ! -f "$web_dir/package.json" ]; then
		return 0
	fi

	npm_cache_dir="${npm_config_cache:-${NPM_CONFIG_CACHE:-${HOME:-/tmp}/.npm}}"
	if [ -n "$npm_cache_dir" ]; then
		mkdir -p "$npm_cache_dir"
		export npm_config_cache="$npm_cache_dir"
	fi

	if ! command -v npm >/dev/null 2>&1; then
		printf 'warning: npm not found (checked PATH, %s/.local/bin); shared npm cache dir prepared, skipping web/node_modules hydration.\n' "${HOME:-~}" >&2
		return 0
	fi

	lockfile="$web_dir/package-lock.json"
	stamp="$web_dir/node_modules/.tree-bootstrap.lock"

	if [ -f "$lockfile" ] && [ -d "$web_dir/node_modules" ] && [ -f "$stamp" ] && cmp -s "$lockfile" "$stamp"; then
		printf 'carlos worktree bootstrap: web/node_modules up to date (npm %s, cache %s)\n' "$(npm --version)" "$npm_cache_dir"
		return 0
	fi

	printf 'carlos worktree bootstrap: hydrating web/node_modules (npm %s, cache %s)\n' "$(npm --version)" "$npm_cache_dir"
	if [ -f "$lockfile" ]; then
		npm --prefix "$web_dir" ci --prefer-offline --no-audit --no-fund
		cp "$lockfile" "$stamp"
	else
		npm --prefix "$web_dir" install --prefer-offline --no-audit --no-fund
	fi
}

bootstrap_go
bootstrap_web

printf 'carlos worktree bootstrap complete.\n'
