#!/usr/bin/env bash
set -euo pipefail

MODE="${1:---fast}"
ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT_DIR"

echo "==> [Gate: $MODE] gofmt prüfen"
UNFORMATTED="$(gofmt -l .)"
if [[ -n "$UNFORMATTED" ]]; then
  echo "Unformatierte Go-Dateien gefunden:"
  echo "$UNFORMATTED"
  exit 1
fi

echo "==> [Gate: $MODE] Repo-Root-Hygiene prüfen"
for stray in s0lite nohup.out; do
  if [[ -e "$ROOT_DIR/$stray" ]]; then
    echo "Unerlaubtes Laufzeit-/Build-Artefakt im Repo-Root gefunden: ./$stray" >&2
    exit 1
  fi
done

echo "==> [Gate: $MODE] Zero-Dependency-Prüfung (go.mod)"
if grep -qE '^require\b' go.mod; then
  echo "Unerwarteter externer require-Block in go.mod gefunden"
  exit 1
fi

echo "==> [Gate: $MODE] go vet ./..."
go vet ./...

case "$MODE" in
  --fast)
    echo "==> [Gate: --fast] go test ./..."
    go test ./...
    ;;
  --merge)
    echo "==> [Gate: --merge] go test -race -count=1 ./..."
    go test -race -count=1 ./...
    if command -v golangci-lint >/dev/null 2>&1; then
      echo "==> [Gate: --merge] golangci-lint run ./..."
      golangci-lint run ./...
    elif [[ "${CI:-}" == "true" ]]; then
      echo "FEHLER: golangci-lint ist für --merge in CI erforderlich." >&2
      exit 1
    else
      echo "Hinweis: golangci-lint nicht installiert (übersprungen im --merge-Lauf)."
    fi
    if command -v deadcode >/dev/null 2>&1; then
      echo "==> [Gate: --merge] deadcode ./cmd/s0lite"
      DEAD_OUT="$(deadcode ./cmd/s0lite)"
      if [[ -n "$DEAD_OUT" ]]; then
        echo "Nicht erreichbarer Produktionscode gefunden:" >&2
        echo "$DEAD_OUT" >&2
        exit 1
      fi
    elif [[ "${CI:-}" == "true" ]]; then
      echo "FEHLER: deadcode ist für --merge in CI erforderlich." >&2
      exit 1
    else
      echo "Hinweis: deadcode nicht installiert (übersprungen im lokalen --merge-Lauf)."
    fi
    if command -v staticcheck >/dev/null 2>&1; then
      echo "==> [Gate: --merge] staticcheck ./..."
      staticcheck -checks='all,-QF*,-ST1000,-ST1003,-ST1005,-ST1016,-ST1020,-ST1021,-ST1022,-ST1023' ./...
    elif [[ "${CI:-}" == "true" ]]; then
      echo "FEHLER: staticcheck ist für --merge in CI erforderlich." >&2
      exit 1
    else
      echo "Hinweis: staticcheck nicht installiert (übersprungen im lokalen --merge-Lauf)."
    fi
    if command -v govulncheck >/dev/null 2>&1; then
      echo "==> [Gate: --merge] govulncheck ./..."
      govulncheck ./...
    elif [[ "${CI:-}" == "true" ]]; then
      echo "FEHLER: govulncheck ist für --merge in CI erforderlich." >&2
      exit 1
    else
      echo "Hinweis: govulncheck nicht installiert (übersprungen im lokalen --merge-Lauf)."
    fi
    ;;
  --release)
    echo "==> [Gate: --release] go test -race -count=1 ./..."
    go test -race -count=1 ./...
    if command -v golangci-lint >/dev/null 2>&1; then
      echo "==> [Gate: --release] golangci-lint run ./..."
      golangci-lint run ./...
    else
      echo "FEHLER: golangci-lint ist für --release erforderlich." >&2
      exit 1
    fi
    if command -v deadcode >/dev/null 2>&1; then
      echo "==> [Gate: --release] deadcode ./cmd/s0lite"
      DEAD_OUT="$(deadcode ./cmd/s0lite)"
      if [[ -n "$DEAD_OUT" ]]; then
        echo "Nicht erreichbarer Produktionscode gefunden:" >&2
        echo "$DEAD_OUT" >&2
        exit 1
      fi
    else
      echo "FEHLER: deadcode ist für --release erforderlich." >&2
      exit 1
    fi
    if command -v staticcheck >/dev/null 2>&1; then
      echo "==> [Gate: --release] staticcheck ./..."
      staticcheck -checks='all,-QF*,-ST1000,-ST1003,-ST1005,-ST1016,-ST1020,-ST1021,-ST1022,-ST1023' ./...
    else
      echo "FEHLER: staticcheck ist für --release erforderlich." >&2
      exit 1
    fi
    echo "==> [Gate: --release] Build-Check"
    go build -o /tmp/s0lite-release-check ./cmd/s0lite
    rm -f /tmp/s0lite-release-check
    if command -v govulncheck >/dev/null 2>&1; then
      echo "==> [Gate: --release] govulncheck ./..."
      govulncheck ./...
    else
      echo "FEHLER: govulncheck ist für --release erforderlich."
      exit 1
    fi
    ;;
  *)
    echo "Verwendung: $0 [--fast|--merge|--release]" >&2
    exit 2
    ;;
esac

echo "==> [Gate: $MODE] BESTANDEN"
