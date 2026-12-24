#!/usr/bin/env sh
set -eu

REPO="${S0LITE_REPO:-Sternrassler/s0lite}"
INSTALL_DIR="${S0LITE_INSTALL_DIR:-$HOME/.s0lite/bin}"
VERSION="${S0LITE_VERSION:-latest}"

os_raw="${S0LITE_OS_OVERRIDE:-$(uname -s)}"
case "$os_raw" in
  Linux|linux)   OS="linux" ;;
  Darwin|darwin) OS="darwin" ;;
  *)
    echo "Nicht unterstütztes Betriebssystem: $os_raw (unterstützt: Linux und macOS/Darwin amd64/arm64)" >&2
    exit 1
    ;;
esac

arch_raw="${S0LITE_ARCH_OVERRIDE:-$(uname -m)}"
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
  case "$url" in
    file://*)
      src_path="${url#file://}"
      if [ ! -f "$src_path" ]; then
        echo "Fehler: Lokale Datei nicht gefunden: $src_path" >&2
        exit 1
      fi
      cp "$src_path" "$out"
      return 0
      ;;
    https://*) ;;
    *)
      echo "Fehler: Unsichere Download-URL abgelehnt (nur https:// erlaubt): $url" >&2
      exit 1
      ;;
  esac
  if command -v curl >/dev/null 2>&1; then
    curl --proto '=https' --proto-redir '=https' -fsSL "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    wget --https-only -qO "$out" "$url"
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

# parse_manifest zerlegt JSON string-sicher an unquotierten Klammern/Kommata,
# sodass sowohl formatiertes als auch einzeiliges/kompaktes release.json ohne
# Python-Abhängigkeit (vermeidet macOS Xcode-CLT-Popup) zuverlässig gelesen wird.
parse_manifest() {
  manifest_file="$1"
  target_platform="$2"
  awk '
    {
      n = length($0)
      for (i = 1; i <= n; i++) {
        c = substr($0, i, 1)
        if (in_str) {
          tok = tok c
          if (esc) {
            esc = 0
          } else if (c == "\\") {
            esc = 1
          } else if (c == "\"") {
            in_str = 0
          }
        } else {
          if (c == "\"") {
            in_str = 1
            tok = tok c
          } else if (c == "{" || c == "}" || c == ",") {
            if (tok != "") {
              print tok
              tok = ""
            }
            print c
          } else if (c !~ /[[:space:]]/) {
            tok = tok c
          }
        }
      }
    }
    END {
      if (tok != "") print tok
    }
  ' "$manifest_file" | awk -v plat="$target_platform" '
    function unquote(s) {
      sub(/^"/, "", s)
      sub(/"$/, "", s)
      gsub(/\\\//, "/", s)
      return s
    }
    function split_kv(line,    pos) {
      pos = index(line, ":")
      if (pos == 0) {
        k = ""
        v = ""
        return
      }
      k = unquote(substr(line, 1, pos - 1))
      v = substr(line, pos + 1)
    }
    $0 == "{" {
      depth++
      if (pending_platforms && depth == 2) {
        platforms_depth = 2
        pending_platforms = 0
      } else if (pending_target && depth == 3) {
        target_depth = 3
        pending_target = 0
      }
      next
    }
    $0 == "}" {
      if (depth == target_depth) target_depth = 0
      if (depth == platforms_depth) platforms_depth = 0
      depth--
      next
    }
    $0 == "," { next }
    {
      split_kv($0)
      if (depth == 1 && k == "version" && v ~ /^"/) {
        ver = unquote(v)
      } else if (depth == 1 && k == "platforms" && v == "") {
        pending_platforms = 1
      } else if (depth == platforms_depth && k == plat && v == "") {
        pending_target = 1
      } else if (depth == target_depth && k == "url" && v ~ /^"/) {
        url = unquote(v)
      } else if (depth == target_depth && k == "sha256" && v ~ /^"/) {
        sha = unquote(v)
      }
    }
    END {
      if (ver != "" && url != "" && sha != "") {
        print ver
        print url
        print sha
      }
    }
  '
}

if [ -n "${S0LITE_MANIFEST_URL:-}" ]; then
  MANIFEST_URL="$S0LITE_MANIFEST_URL"
elif [ "$VERSION" = "latest" ]; then
  MANIFEST_URL="https://github.com/${REPO}/releases/latest/download/release.json"
else
  TAG="$VERSION"
  case "$TAG" in
    v*) ;;
    *) TAG="v${TAG}" ;;
  esac
  MANIFEST_URL="https://github.com/${REPO}/releases/download/${TAG}/release.json"
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/s0lite-install.XXXXXX")"
STAGE_BIN=""
cleanup() {
  rm -rf "$TMP_DIR"
  if [ -n "$STAGE_BIN" ] && [ -f "$STAGE_BIN" ]; then
    rm -f "$STAGE_BIN"
  fi
}
trap cleanup EXIT INT TERM

MANIFEST="$TMP_DIR/release.json"
echo "Lade Release-Manifest: $MANIFEST_URL"
fetch "$MANIFEST_URL" "$MANIFEST"

PLATFORM="${OS}/${ARCH}"
ASSET_INFO="$(parse_manifest "$MANIFEST" "$PLATFORM")"

if [ -z "$ASSET_INFO" ]; then
  echo "Fehler: Plattform ${PLATFORM} nicht in release.json gefunden" >&2
  exit 1
fi

REL_VER="$(printf '%s\n' "$ASSET_INFO" | sed -n '1p')"
ASSET_URL="$(printf '%s\n' "$ASSET_INFO" | sed -n '2p')"
WANT_SHA="$(printf '%s\n' "$ASSET_INFO" | sed -n '3p')"

if [ -z "$REL_VER" ] || [ -z "$ASSET_URL" ] || [ -z "$WANT_SHA" ]; then
  echo "Fehler: Unvollständige Manifest-Daten für ${PLATFORM}" >&2
  exit 1
fi

BIN_TMP="$TMP_DIR/s0lite"
echo "Lade s0lite ${REL_VER} (${PLATFORM})..."
fetch "$ASSET_URL" "$BIN_TMP"

GOT_SHA="$(sha256_file "$BIN_TMP")"
if [ -z "$GOT_SHA" ] || [ "$GOT_SHA" != "$WANT_SHA" ]; then
  echo "SHA-256-Prüfung fehlgeschlagen: erwartet=${WANT_SHA}, erhalten=${GOT_SHA}" >&2
  exit 1
fi

mkdir -p "$INSTALL_DIR"
TARGET_BIN="${INSTALL_DIR}/s0lite"
if [ -d "$TARGET_BIN" ]; then
  echo "Fehler: Zielpfad ${TARGET_BIN} ist ein Verzeichnis" >&2
  exit 1
fi

STAGE_BIN="$(mktemp "${INSTALL_DIR}/.s0lite-stage.XXXXXX")"
cp "$BIN_TMP" "$STAGE_BIN"
chmod 0755 "$STAGE_BIN"
mv -f "$STAGE_BIN" "$TARGET_BIN"
STAGE_BIN=""

echo "Installiert: ${TARGET_BIN} (${REL_VER})"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *) echo "Hinweis: Füge ${INSTALL_DIR} zu deinem PATH hinzu." ;;
esac
