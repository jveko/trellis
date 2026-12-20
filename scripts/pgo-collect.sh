#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."

tmp="$(mktemp -d)"
cleanup() {
  rm -rf "$tmp"
  rm -f httpapi.test search.test
}
trap cleanup EXIT

go test -run='^$' -bench='Benchmark(EncodeSearchResponse|HandleSearch)' -benchtime=2s -cpuprofile="$tmp/http.pprof" ./internal/httpapi
go test -run='^$' -bench='BenchmarkFuse' -benchtime=2s -cpuprofile="$tmp/search.pprof" ./internal/search

mkdir -p cmd/trellis
go tool pprof -proto -output=cmd/trellis/default.pgo "$tmp/http.pprof" "$tmp/search.pprof"

ls -lh cmd/trellis/default.pgo
