#!/usr/bin/env sh
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
REPO_ROOT="$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)"
INSTALL_DIR="${S0LITE_INSTALL_DIR:-$HOME/.s0lite/bin}"

if [ -n "${S0LITE_VERSION:-}" ]; then
  VERSION="${S0LITE_VERSION#v}"
else
  VERSION="$(git -C "$REPO_ROOT" describe --tags --abbrev=0 2>/dev/null | sed 's/^v//')"
fi

if [ -z "$VERSION" ]; then
  echo "Fehler: Konnte keine Version ermitteln (setze S0LITE_VERSION oder erstelle ein Git-Tag)." >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

BUILT_BIN="$TMP_DIR/s0lite"
LDFLAGS="-s -w -X github.com/Sternrassler/s0lite/internal/core.Version=${VERSION}"

echo "Baue s0lite ${VERSION}..."
(cd "$REPO_ROOT" && go build -trimpath -ldflags="$LDFLAGS" -o "$BUILT_BIN" ./cmd/s0lite)
chmod 0755 "$BUILT_BIN"

GOT_VER="$(env -u S0LITE_SESSION "$BUILT_BIN" --version)"
case "$GOT_VER" in
  *"$VERSION"*) ;;
  *)
    echo "Fehler: Gebaute Version unerwartet: '${GOT_VER}' (erwartet '${VERSION}')" >&2
    exit 1
    ;;
esac

install_target() {
  target="$1"
  target_dir="$(dirname -- "$target")"
  mkdir -p "$target_dir"
  stage="$(mktemp "${target_dir}/.s0lite-stage.XXXXXX")"
  cp "$BUILT_BIN" "$stage"
  chmod 0755 "$stage"
  mv -f "$stage" "$target"
  echo "Installiert: ${target} (${GOT_VER})"
}

if [ "$#" -gt 0 ]; then
  for target in "$@"; do
    install_target "$target"
  done
else
  install_target "${INSTALL_DIR}/s0lite"
  install_target "${REPO_ROOT}/s0lite"
fi
