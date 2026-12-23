#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

version="${1:-${VERSION:-dev}}"
commit="${COMMIT:-$(git rev-parse --short HEAD 2>/dev/null || echo unknown)}"
build_date="${BUILD_DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
ldflags="-s -w -X main.version=${version} -X main.commit=${commit} -X main.buildDate=${build_date}"

mkdir -p bin

CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$ldflags" -o bin/trellis ./cmd/trellis
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$ldflags" -o bin/trellisctl ./cmd/trellisctl
CGO_ENABLED=0 go build -trimpath -buildvcs=false -ldflags="$ldflags" -o bin/trellis-eval ./cmd/trellis-eval

echo "built trellis ${version} (commit ${commit}, built ${build_date})"
ls -lh bin/trellis bin/trellisctl bin/trellis-eval
