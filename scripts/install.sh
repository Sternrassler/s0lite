#!/usr/bin/env sh
set -eu

REPO="${S0LITE_REPO:-Sternrassler/s0lite}"
INSTALL_DIR="${S0LITE_INSTALL_DIR:-$HOME/.s0lite/bin}"
VERSION="${S0LITE_VERSION:-latest}"

os_raw="$(uname -s)"
case "$os_raw" in
  Linux)  OS="linux" ;;
  Darwin) OS="darwin" ;;
  *)
    echo "Nicht unterstütztes Betriebssystem: $os_raw (nur Linux und macOS)" >&2
    exit 1
    ;;
esac

arch_raw="$(uname -m)"
case "$arch_raw" in
  x86_64|amd64)   ARCH="amd64" ;;
  arm64|aarch64)  ARCH="arm64" ;;
  *)
    echo "Nicht unterstützte Architektur: $arch_raw (nur amd64 und arm64)" >&2
    exit 1
    ;;
esac

fetch() {
  url="$1"
  out="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    wget -qO "$out" "$url"
  else
    echo "Fehler: curl oder wget erforderlich" >&2
    exit 1
  fi
}

sha256_file() {
  file="$1"
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$file" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$file" | awk '{print $1}'
  else
    echo "Fehler: sha256sum oder shasum erforderlich" >&2
    exit 1
  fi
}

if [ "$VERSION" = "latest" ]; then
  MANIFEST_URL="https://github.com/${REPO}/releases/latest/download/release.json"
else
  TAG="$VERSION"
  case "$TAG" in
    v*) ;;
    *) TAG="v${TAG}" ;;
  esac
  MANIFEST_URL="https://github.com/${REPO}/releases/download/${TAG}/release.json"
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

MANIFEST="$TMP_DIR/release.json"
echo "Lade Release-Manifest: $MANIFEST_URL"
fetch "$MANIFEST_URL" "$MANIFEST"

PLATFORM="${OS}/${ARCH}"
ASSET_INFO="$(
  python3 - "$MANIFEST" "$PLATFORM" <<'PY' 2>/dev/null || true
import json, sys
data = json.load(open(sys.argv[1]))
p = data.get("platforms", {}).get(sys.argv[2], {})
if p.get("url") and p.get("sha256"):
    print(data.get("version", ""))
    print(p["url"])
    print(p["sha256"])
PY
)"

if [ -z "$ASSET_INFO" ]; then
  echo "Fehler: Plattform ${PLATFORM} nicht in release.json gefunden (python3 erforderlich)" >&2
  exit 1
fi

REL_VER="$(printf '%s\n' "$ASSET_INFO" | sed -n '1p')"
ASSET_URL="$(printf '%s\n' "$ASSET_INFO" | sed -n '2p')"
WANT_SHA="$(printf '%s\n' "$ASSET_INFO" | sed -n '3p')"

BIN_TMP="$TMP_DIR/s0lite"
echo "Lade s0lite ${REL_VER} (${PLATFORM})..."
fetch "$ASSET_URL" "$BIN_TMP"

GOT_SHA="$(sha256_file "$BIN_TMP")"
if [ "$GOT_SHA" != "$WANT_SHA" ]; then
  echo "SHA-256-Prüfung fehlgeschlagen: erwartet=${WANT_SHA}, erhalten=${GOT_SHA}" >&2
  exit 1
fi

mkdir -p "$INSTALL_DIR"
chmod +x "$BIN_TMP"
mv "$BIN_TMP" "${INSTALL_DIR}/s0lite"

echo "Installiert: ${INSTALL_DIR}/s0lite (${REL_VER})"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *) echo "Hinweis: Füge ${INSTALL_DIR} zu deinem PATH hinzu." ;;
esac
