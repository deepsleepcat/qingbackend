#!/usr/bin/env bash
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT_DIR="$(cd "$SCRIPT_DIR/.." && pwd)"
GO_BIN="${1:-${GO_BIN:-go}}"
if ! command -v "$GO_BIN" >/dev/null; then
  echo "找不到 Go 工具链，请传入 go 可执行文件路径" >&2
  exit 1
fi

mkdir -p "$ROOT_DIR/dist"
cd "$ROOT_DIR"
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 GOFLAGS=-buildvcs=false \
  "$GO_BIN" build -trimpath -ldflags "-s -w -X ohmytx/community/internal/version.Version=${VERSION:-dev}" \
  -o "$ROOT_DIR/dist/qingbackend.exe" ./cmd/qingbackend
echo "构建完成: $ROOT_DIR/dist/qingbackend.exe"
