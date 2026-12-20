#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

unformatted="$(gofmt -l .)"
if [ -n "$unformatted" ]; then
  echo "gofmt check failed; format these files:" >&2
  printf '%s\n' "$unformatted" >&2
  exit 1
fi

go vet ./...
golangci-lint run ./...
go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...
