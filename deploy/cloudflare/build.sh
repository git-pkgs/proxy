#!/bin/sh
set -eu
cd "$(dirname "$0")/../.."
out=deploy/cloudflare/build
mkdir -p "$out"
temp=$(mktemp "$out/documents.XXXXXX")
trap 'rm -f "$temp"' EXIT
go run ./cmd/proxy-worker > "$temp"
mv "$temp" "$out/documents.json"
