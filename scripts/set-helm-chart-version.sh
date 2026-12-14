#!/usr/bin/env bash
set -euo pipefail

: "${CHART_VERSION:?Set CHART_VERSION}"
: "${CHART_IMAGE_TAG:?Set CHART_IMAGE_TAG}"

if [[ ! "$CHART_VERSION" =~ ^[0-9A-Za-z.+-]+$ || ! "$CHART_IMAGE_TAG" =~ ^[0-9A-Za-z._-]+$ ]]; then
    echo "CHART_VERSION and CHART_IMAGE_TAG contain unsupported characters" >&2
    exit 1
fi

chart_file=charts/observer/Chart.yaml
sed -i.bak "s|^version:.*|version: ${CHART_VERSION}|" "$chart_file"
sed -i.bak "s|^appVersion:.*|appVersion: \"${CHART_IMAGE_TAG}\"|" "$chart_file"
rm -f "${chart_file}.bak"
