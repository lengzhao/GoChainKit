#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/../examples/gck"
export GOWORK=off
case ${1:-test} in
  test)
    go vet ./...
    go test -race -count=1 -v ./...
    ;;
  build)
    go build -o "${2:?supply an absolute output path}" .
    ;;
  run) go run . ;;
  *) echo 'usage: scripts/gck-spc.sh [test|build /absolute/output|run]' >&2; exit 2 ;;
esac
