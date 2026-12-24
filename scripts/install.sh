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

# parse_manifest validiert und liest release.json gemäß RFC-8259-JSON-Grammatik
# in einem einzelnen POSIX-awk-Prozess ohne Python-Abhängigkeit.
parse_manifest() {
  manifest_file="$1"
  target_platform="$2"
  raw_len="$(LC_ALL=C wc -c < "$manifest_file" | tr -d '[:space:]')"
  no_nul_len="$(LC_ALL=C tr -d '\000' < "$manifest_file" | LC_ALL=C wc -c | tr -d '[:space:]')"
  if [ "$raw_len" != "$no_nul_len" ]; then
    return 0
  fi
  LC_ALL=C awk -v plat="$target_platform" '
    BEGIN {
      nl = sprintf("%c", 10)
      cr = sprintf("%c", 13)
      tab = sprintf("%c", 9)
      for (i = 1; i <= 255; i++) {
        ord[sprintf("%c", i)] = i
      }
    }
    function skip_ws(    c) {
      while (pos <= len) {
        c = substr(buf, pos, 1)
        if (c == " " || c == tab || c == nl || c == cr) {
          pos++
        } else {
          break
        }
      }
    }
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
    function parse_string(allow_nul,    c, b1, b2, b3, b4, e, cp, low, out) {
      if (pos > len || substr(buf, pos, 1) != "\"") {
        json_err = 1
        return ""
      }
      pos++
      out = ""
      while (pos <= len) {
        c = substr(buf, pos, 1)
        if (c == "\"") {
          pos++
          return out
        }
        if (!(c in ord) || ord[c] < 32) {
          json_err = 1
          return ""
        }
        b1 = ord[c]
        if (b1 >= 128) {
          if (b1 >= 194 && b1 <= 223) {
            if (pos + 1 > len) { json_err = 1; return "" }
            b2 = ord[substr(buf, pos + 1, 1)]
            if (b2 < 128 || b2 > 191) { json_err = 1; return "" }
            out = out substr(buf, pos, 2)
            pos += 2
            continue
          } else if (b1 >= 224 && b1 <= 239) {
            if (pos + 2 > len) { json_err = 1; return "" }
            b2 = ord[substr(buf, pos + 1, 1)]
            b3 = ord[substr(buf, pos + 2, 1)]
            if (b3 < 128 || b3 > 191) { json_err = 1; return "" }
            if ((b1 == 224 && (b2 < 160 || b2 > 191)) ||
                (b1 == 237 && (b2 < 128 || b2 > 159)) ||
                (b1 != 224 && b1 != 237 && (b2 < 128 || b2 > 191))) {
              json_err = 1
              return ""
            }
            out = out substr(buf, pos, 3)
            pos += 3
            continue
          } else if (b1 >= 240 && b1 <= 244) {
            if (pos + 3 > len) { json_err = 1; return "" }
            b2 = ord[substr(buf, pos + 1, 1)]
            b3 = ord[substr(buf, pos + 2, 1)]
            b4 = ord[substr(buf, pos + 3, 1)]
            if (b3 < 128 || b3 > 191 || b4 < 128 || b4 > 191) { json_err = 1; return "" }
            if ((b1 == 240 && (b2 < 144 || b2 > 191)) ||
                (b1 == 244 && (b2 < 128 || b2 > 143)) ||
                (b1 >= 241 && b1 <= 243 && (b2 < 128 || b2 > 191))) {
              json_err = 1
              return ""
            }
            out = out substr(buf, pos, 4)
            pos += 4
            continue
          } else {
            json_err = 1
            return ""
          }
        }
        if (c != "\\") {
          out = out c
          pos++
          continue
        }
        pos++
        if (pos > len) {
          json_err = 1
          return ""
        }
        e = substr(buf, pos, 1)
        if (e == "\"" || e == "\\" || e == "/") {
          out = out e
          pos++
        } else if (e == "b") {
          out = out sprintf("%c", 8)
          pos++
        } else if (e == "f") {
          out = out sprintf("%c", 12)
          pos++
        } else if (e == "n") {
          out = out nl
          pos++
        } else if (e == "r") {
          out = out cr
          pos++
        } else if (e == "t") {
          out = out tab
          pos++
        } else if (e == "u") {
          if (pos + 4 > len) {
            json_err = 1
            return ""
          }
          cp = hex4(substr(buf, pos + 1, 4))
          if (cp < 0) {
            json_err = 1
            return ""
          }
          pos += 5
          if (cp >= 55296 && cp <= 56319) {
            if (pos + 5 > len || substr(buf, pos, 2) != "\\u") {
              json_err = 1
              return ""
            }
            low = hex4(substr(buf, pos + 2, 4))
            if (low < 56320 || low > 57343) {
              json_err = 1
              return ""
            }
            cp = 65536 + (cp - 55296) * 1024 + (low - 56320)
            pos += 6
          } else if (cp >= 56320 && cp <= 57343) {
            json_err = 1
            return ""
          }
          out = out utf8_encode(cp, allow_nul)
          if (json_err) return ""
        } else {
          json_err = 1
          return ""
        }
      }
      json_err = 1
      return ""
    }
    function parse_number(    c, digits) {
      if (substr(buf, pos, 1) == "-") {
        pos++
      }
      if (pos > len) {
        json_err = 1
        return
      }
      c = substr(buf, pos, 1)
      if (c == "0") {
        pos++
        if (pos <= len) {
          c = substr(buf, pos, 1)
          if (c >= "0" && c <= "9") {
            json_err = 1
            return
          }
        }
      } else if (c >= "1" && c <= "9") {
        pos++
        while (pos <= len) {
          c = substr(buf, pos, 1)
          if (c >= "0" && c <= "9") pos++
          else break
        }
      } else {
        json_err = 1
        return
      }
      if (pos <= len && substr(buf, pos, 1) == ".") {
        pos++
        digits = 0
        while (pos <= len) {
          c = substr(buf, pos, 1)
          if (c >= "0" && c <= "9") {
            pos++
            digits++
          } else {
            break
          }
        }
        if (digits == 0) {
          json_err = 1
          return
        }
      }
      if (pos <= len) {
        c = substr(buf, pos, 1)
        if (c == "e" || c == "E") {
          pos++
          if (pos <= len) {
            c = substr(buf, pos, 1)
            if (c == "+" || c == "-") pos++
          }
          digits = 0
          while (pos <= len) {
            c = substr(buf, pos, 1)
            if (c >= "0" && c <= "9") {
              pos++
              digits++
            } else {
              break
            }
          }
          if (digits == 0) {
            json_err = 1
            return
          }
        }
      }
    }
    function parse_array(    c) {
      if (++rec_depth > 64) {
        json_err = 1
        return
      }
      pos++
      skip_ws()
      if (pos <= len && substr(buf, pos, 1) == "]") {
        pos++
        rec_depth--
        return
      }
      while (!json_err) {
        parse_value("")
        if (json_err) break
        skip_ws()
        if (pos > len) {
          json_err = 1
          break
        }
        c = substr(buf, pos, 1)
        if (c == "]") {
          pos++
          rec_depth--
          return
        }
        if (c != ",") {
          json_err = 1
          break
        }
        pos++
      }
      rec_depth--
    }
    function parse_object(ctx,    c, key, child_ctx) {
      if (++rec_depth > 64) {
        json_err = 1
        return
      }
      pos++
      skip_ws()
      if (pos <= len && substr(buf, pos, 1) == "}") {
        pos++
        rec_depth--
        return
      }
      while (!json_err) {
        skip_ws()
        if (pos > len || substr(buf, pos, 1) != "\"") {
          json_err = 1
          break
        }
        key = parse_string(1)
        if (json_err) break
        skip_ws()
        if (pos > len || substr(buf, pos, 1) != ":") {
          json_err = 1
          break
        }
        pos++
        child_ctx = ""
        if (ctx == "root") {
          if (key == "version") child_ctx = "ver"
          else if (key == "platforms") child_ctx = "platforms_val"
        } else if (ctx == "platforms") {
          if (key == plat) child_ctx = "target_val"
        } else if (ctx == "target") {
          if (key == "url") child_ctx = "url"
          else if (key == "sha256") child_ctx = "sha"
        }
        skip_ws()
        if (child_ctx == "platforms_val") {
          if (pos > len || substr(buf, pos, 1) != "{") {
            json_err = 1
            break
          }
          url = ""
          sha = ""
          parse_object("platforms")
        } else if (child_ctx == "target_val") {
          if (pos > len || substr(buf, pos, 1) != "{") {
            json_err = 1
            break
          }
          url = ""
          sha = ""
          parse_object("target")
        } else if (child_ctx == "ver" || child_ctx == "url" || child_ctx == "sha") {
          if (pos > len || substr(buf, pos, 1) != "\"") {
            json_err = 1
            break
          }
          parse_value(child_ctx)
        } else {
          parse_value("")
        }
        if (json_err) break
        skip_ws()
        if (pos > len) {
          json_err = 1
          break
        }
        c = substr(buf, pos, 1)
        if (c == "}") {
          pos++
          rec_depth--
          return
        }
        if (c != ",") {
          json_err = 1
          break
        }
        pos++
      }
      rec_depth--
    }
    function parse_value(ctx,    c) {
      skip_ws()
      if (pos > len) {
        json_err = 1
        return
      }
      c = substr(buf, pos, 1)
      if (c == "{") {
        parse_object("")
      } else if (c == "[") {
        parse_array()
      } else if (c == "\"") {
        if (ctx == "ver") ver = parse_string(0)
        else if (ctx == "url") url = parse_string(0)
        else if (ctx == "sha") sha = tolower(parse_string(0))
        else parse_string(1)
      } else if (c == "t") {
        if (substr(buf, pos, 4) == "true") pos += 4
        else json_err = 1
      } else if (c == "f") {
        if (substr(buf, pos, 5) == "false") pos += 5
        else json_err = 1
      } else if (c == "n") {
        if (substr(buf, pos, 4) == "null") pos += 4
        else json_err = 1
      } else if (c == "-" || (c >= "0" && c <= "9")) {
        parse_number()
      } else {
        json_err = 1
      }
    }
    {
      buf = (NR == 1 ? $0 : buf nl $0)
    }
    END {
      len = length(buf)
      pos = 1
      skip_ws()
      if (pos > len || substr(buf, pos, 1) != "{") {
        json_err = 1
      } else {
        parse_object("root")
        skip_ws()
        if (pos <= len) json_err = 1
      }
      if (!json_err && ver != "" && url != "" && sha != "" &&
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
