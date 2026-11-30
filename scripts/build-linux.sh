#!/usr/bin/env bash
set -euo pipefail

project_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd -P)"
output_root="$project_root/dist"
mkdir -p "$output_root/linux-amd64" "$output_root/linux-arm64" "$output_root/linux-armv7"

build_target() {
	local name="$1"
	local architecture="$2"
	local arm_level="${3:-}"
	local destination="$output_root/$name/penta"
	if [[ "$architecture" == "arm" ]]; then
		GOOS=linux GOARCH=arm GOARM="$arm_level" CGO_ENABLED=0 "$project_root/scripts/go.sh" build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=dev" -o "$destination" "$project_root/cmd/penta"
	else
		GOOS=linux GOARCH="$architecture" CGO_ENABLED=0 "$project_root/scripts/go.sh" build -trimpath -buildvcs=false -ldflags="-s -w -X main.version=dev" -o "$destination" "$project_root/cmd/penta"
	fi
}

build_target linux-amd64 amd64
build_target linux-arm64 arm64
build_target linux-armv7 arm 7

(
	cd "$output_root"
	sha256sum linux-amd64/penta linux-arm64/penta linux-armv7/penta > SHA256SUMS
)
