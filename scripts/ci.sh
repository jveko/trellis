#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

if [ -f web/package.json ]; then
  (
    cd web
    npm ci --no-audit --no-fund
    npm exec -- vp check
    npm run build
  )
fi

unformatted="$(gofmt -l . | grep -v '^web/' || true)"
if [ -n "$unformatted" ]; then
  echo "gofmt check failed; format these files:" >&2
  printf '%s\n' "$unformatted" >&2
  exit 1
fi

go vet ./...
golangci-lint run ./...
go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...
