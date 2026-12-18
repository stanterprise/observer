#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
  echo "usage: $0 <binary-name> <package>" >&2
  exit 2
fi

binary=$1
package=$2
mkdir -p bin

if [[ "$binary" == "migrate" ]]; then
  go build -o "bin/$binary" "$package"
  exit
fi

version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
commit=${COMMIT:-$(git rev-parse HEAD 2>/dev/null || echo unknown)}
build_date=${BUILD_DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}
ldflags="-X github.com/stanterprise/observer/internal/version.Version=$version -X github.com/stanterprise/observer/internal/version.Commit=$commit -X github.com/stanterprise/observer/internal/version.BuildDate=$build_date"

go build -ldflags "$ldflags" -o "bin/$binary" "$package"
