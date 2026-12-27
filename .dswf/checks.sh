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
if command -v golangci-lint >/dev/null 2>&1; then
  golangci-lint run ./...
elif [[ "${CI:-}" == "true" ]]; then
  echo "FEHLER: golangci-lint ist in CI erforderlich." >&2
  exit 1
else
  echo "Hinweis: golangci-lint nicht im PATH (übersprungen)." >&2
fi
go test ./...
