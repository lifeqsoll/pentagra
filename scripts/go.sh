#!/usr/bin/env bash
set -euo pipefail

project_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
mkdir -p "$project_root/.cache/go-mod" "$project_root/.cache/go-build" "$project_root/.cache/go-path"

export GOMODCACHE="$project_root/.cache/go-mod"
export GOCACHE="$project_root/.cache/go-build"
export GOPATH="$project_root/.cache/go-path"
export GOTOOLCHAIN=local
export PENTA_ROOT="$project_root"

exec go "$@"
