#!/usr/bin/env bash
set -euo pipefail

# --- Go ---
if ! command -v go >/dev/null 2>&1 || ! command -v gofmt >/dev/null 2>&1; then
  echo "Erforderliche Go-Tools (go, gofmt) nicht gefunden." >&2
  exit 1
fi
unformatted="$(gofmt -l .)"
if [[ -n "${unformatted}" ]]; then
  echo "Unformatierte Go-Dateien gefunden:" >&2
  printf '%s\n' "${unformatted}" >&2
  exit 1
fi
go vet ./...
go test ./...
