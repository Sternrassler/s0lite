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
    https://*) ;;
    *)
      echo "Fehler: Unsichere Download-URL abgelehnt (nur https:// erlaubt): $url" >&2
      exit 1
      ;;
  esac
  if ! command -v curl >/dev/null 2>&1; then
    echo "Fehler: curl erforderlich" >&2
    exit 1
  fi
  curl --proto '=https' --proto-redir '=https' -fsSL "$url" -o "$out"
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

# parse_manifest zerlegt und prüft JSON in einem einzelnen POSIX-awk-Prozess
# (kein Pipeline-Exit-Code-Verlust) und dekodiert RFC-8259-String-Escapes
# (einschließlich \uXXXX / UTF-16-Surrogate-Pairs) ohne Python-Abhängigkeit.
parse_manifest() {
  manifest_file="$1"
  target_platform="$2"
  LC_ALL=C awk -v plat="$target_platform" '
    function hex_val(ch,    idx) {
      idx = index("0123456789abcdefABCDEF", ch)
      if (idx == 0) return -1
      if (idx <= 16) return idx - 1
      return idx - 7
    }
    function hex4(h,    j, d, acc) {
      if (length(h) != 4) return -1
      acc = 0
      for (j = 1; j <= 4; j++) {
        d = hex_val(substr(h, j, 1))
        if (d < 0) return -1
        acc = acc * 16 + d
      }
      return acc
    }
    function utf8_encode(cp, allow_nul) {
      if (cp == 0) {
        if (allow_nul) return sprintf("%cNUL%c", 28, 28)
        json_err = 1
        return ""
      }
      if (cp < 0 || cp > 1114111) {
        json_err = 1
        return ""
      }
      if (cp <= 127) {
        return sprintf("%c", cp)
      }
      if (cp <= 2047) {
        return sprintf("%c%c", 192 + int(cp / 64), 128 + (cp % 64))
      }
      if (cp <= 65535) {
        return sprintf("%c%c%c", 224 + int(cp / 4096), 128 + (int(cp / 64) % 64), 128 + (cp % 64))
      }
      return sprintf("%c%c%c%c",
        240 + int(cp / 262144),
        128 + (int(cp / 4096) % 64),
        128 + (int(cp / 64) % 64),
        128 + (cp % 64))
    }
    function unquote(s, allow_nul,    n, idx, c, e, cp, low, out) {
      n = length(s)
      if (n < 2 || substr(s, 1, 1) != "\"" || substr(s, n, 1) != "\"") {
        json_err = 1
        return ""
      }
      out = ""
      idx = 2
      while (idx < n) {
        c = substr(s, idx, 1)
        if (c == "\"") {
          json_err = 1
          return ""
        }
        if (c != "\\") {
          out = out c
          idx++
          continue
        }
        idx++
        if (idx >= n) {
          json_err = 1
          return ""
        }
        e = substr(s, idx, 1)
        if (e == "\"" || e == "\\" || e == "/") {
          out = out e
          idx++
        } else if (e == "b") {
          out = out sprintf("%c", 8)
          idx++
        } else if (e == "f") {
          out = out sprintf("%c", 12)
          idx++
        } else if (e == "n") {
          out = out sprintf("%c", 10)
          idx++
        } else if (e == "r") {
          out = out sprintf("%c", 13)
          idx++
        } else if (e == "t") {
          out = out sprintf("%c", 9)
          idx++
        } else if (e == "u") {
          if (idx + 4 >= n) {
            json_err = 1
            return ""
          }
          cp = hex4(substr(s, idx + 1, 4))
          if (cp < 0) {
            json_err = 1
            return ""
          }
          idx += 5
          if (cp >= 55296 && cp <= 56319) {
            if (idx + 5 >= n || substr(s, idx, 2) != "\\u") {
              json_err = 1
              return ""
            }
            low = hex4(substr(s, idx + 2, 4))
            if (low < 56320 || low > 57343) {
              json_err = 1
              return ""
            }
            cp = 65536 + (cp - 55296) * 1024 + (low - 56320)
            idx += 6
          } else if (cp >= 56320 && cp <= 57343) {
            json_err = 1
            return ""
          }
          out = out utf8_encode(cp, allow_nul)
        } else {
          json_err = 1
          return ""
        }
      }
      return out
    }
    function split_kv(line,    n, idx, c, esc_k) {
      k = ""
      v = ""
      has_key = 0
      n = length(line)
      if (n < 3 || substr(line, 1, 1) != "\"") return
      esc_k = 0
      for (idx = 2; idx <= n; idx++) {
        c = substr(line, idx, 1)
        if (esc_k) {
          esc_k = 0
        } else if (c == "\\") {
          esc_k = 1
        } else if (c == "\"") {
          if (substr(line, idx + 1, 1) == ":") {
            k = unquote(substr(line, 1, idx), 1)
            v = substr(line, idx + 2)
            has_key = 1
          }
          return
        }
      }
    }
    function handle_tok(t) {
      if (json_err) return
      if (root_done) {
        json_err = 1
        return
      }
      tok_count++
      if (tok_count == 1 && t != "{") {
        json_err = 1
        return
      }
      if (t == "{") {
        depth++
        kind[depth] = "{"
        if (pending_platforms && depth == 2) {
          platforms_depth = 2
        } else if (pending_target && depth == 3) {
          target_depth = 3
        }
        pending_platforms = 0
        pending_target = 0
        return
      }
      if (t == "}") {
        if (depth <= 0 || kind[depth] != "{") {
          json_err = 1
          return
        }
        if (depth == target_depth) target_depth = 0
        if (depth == platforms_depth) platforms_depth = 0
        delete kind[depth]
        depth--
        if (depth == 0) root_done = 1
        pending_platforms = 0
        pending_target = 0
        return
      }
      if (t == "[") {
        depth++
        kind[depth] = "["
        pending_platforms = 0
        pending_target = 0
        return
      }
      if (t == "]") {
        if (depth <= 0 || kind[depth] != "[") {
          json_err = 1
          return
        }
        delete kind[depth]
        depth--
        if (depth == 0) root_done = 1
        pending_platforms = 0
        pending_target = 0
        return
      }
      if (t == ",") {
        pending_platforms = 0
        pending_target = 0
        return
      }
      pending_platforms = 0
      pending_target = 0
      if (kind[depth] != "{" || (depth != 1 && depth != platforms_depth && depth != target_depth)) {
        return
      }
      split_kv(t)
      if (!has_key || json_err) return
      if (depth == 1 && k == "version" && v ~ /^".*"$/) {
        ver = unquote(v, 0)
      } else if (depth == 1 && k == "platforms" && v == "") {
        pending_platforms = 1
      } else if (platforms_depth > 0 && depth == platforms_depth && k == plat && v == "") {
        pending_target = 1
      } else if (target_depth > 0 && depth == target_depth && k == "url" && v ~ /^".*"$/) {
        url = unquote(v, 0)
      } else if (target_depth > 0 && depth == target_depth && k == "sha256" && v ~ /^".*"$/) {
        sha = tolower(unquote(v, 0))
      }
    }
    {
      if (json_err) next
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
          } else if (c == "{" || c == "}" || c == "[" || c == "]" || c == ",") {
            if (tok != "") {
              handle_tok(tok)
              tok = ""
            }
            handle_tok(c)
          } else if (c != " " && c != "\t" && c != "\r" && c != "\n") {
            tok = tok c
          }
        }
      }
      if (in_str) {
        json_err = 1
      }
    }
    END {
      if (in_str) json_err = 1
      if (!json_err && tok != "") {
        handle_tok(tok)
        tok = ""
      }
      nl = sprintf("%c", 10)
      cr = sprintf("%c", 13)
      if (!json_err && root_done && depth == 0 && ver != "" && url != "" && sha != "" &&
          index(ver, nl) == 0 && index(ver, cr) == 0 &&
          index(url, nl) == 0 && index(url, cr) == 0 &&
          index(sha, nl) == 0 && index(sha, cr) == 0) {
        print ver
        print url
        print sha
      }
    }
  ' "$manifest_file"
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
