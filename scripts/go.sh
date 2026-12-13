#!/usr/bin/env bash
set -euo pipefail

project_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
go_temp_dir="${PENTA_GO_TMPDIR:-${TMPDIR:-/tmp}}"
mkdir -p "$project_root/.cache/go-mod" "$project_root/.cache/go-build" "$project_root/.cache/go-path" "$go_temp_dir"

export GOMODCACHE="$project_root/.cache/go-mod"
export GOCACHE="$project_root/.cache/go-build"
export GOPATH="$project_root/.cache/go-path"
export GOTOOLCHAIN=local
export PENTA_ROOT="$project_root"
export TMPDIR="$go_temp_dir"

exec go "$@"
