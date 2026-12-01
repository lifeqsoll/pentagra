#!/usr/bin/env bash
set -euo pipefail

project_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
dashboard_root="$project_root/internal/dashboard/web"
mkdir -p "$project_root/.cache/npm" "$project_root/.cache/tmp"

npm ci --prefix "$dashboard_root" --cache "$project_root/.cache/npm" --bin-links=false --no-audit --no-fund
npm --prefix "$dashboard_root" run build
