#!/usr/bin/env bash
# Build the Windows installer, keibidrop-<version>-windows-amd64-setup.exe,
# under Git Bash with ISCC; --stage-only stops before ISCC, on any OS. The
# WinFsp MSI is checked against the SHA256 the WinFsp project published.
#
#   installer/windows/build.sh <version> [--dist DIR] [--stage-only]
set -euo pipefail

VERSION=""
DIST="dist"
STAGE_ONLY=0
while [ $# -gt 0 ]; do
  case "$1" in
    --dist) DIST="$2"; shift 2 ;;
    --stage-only) STAGE_ONLY=1; shift ;;
    -*) echo "unknown option $1" >&2; exit 2 ;;
    *) VERSION="$1"; shift ;;
  esac
done
[ -n "$VERSION" ] || { echo "usage: $0 <version> [--dist DIR] [--stage-only]" >&2; exit 2; }
VERSION="${VERSION#v}"

# VersionInfoVersion must be numeric (a.b.c.d); AppVersion keeps the full
# string, so a beta tag (0.6.0-beta.1) still builds.
NUMERIC="$(printf '%s' "$VERSION" | sed -E 's/^([0-9]+\.[0-9]+\.[0-9]+).*$/\1/')"
case "$NUMERIC" in
  [0-9]*.[0-9]*.[0-9]*) ;;
  *) echo "version '$VERSION' does not start with a.b.c" >&2; exit 1 ;;
esac
NUMERIC="$NUMERIC.0"

# The bundled WinFsp: the stable "WinFsp 2026" release (v2.2), the version the
# CI builds against (the winfsp Chocolatey package) and the Chocolatey
# package's minimum. The hash is the one on
# https://github.com/winfsp/winfsp/releases/tag/v2.2.
WINFSP_VERSION="2.2.26323"
WINFSP_URL="https://github.com/winfsp/winfsp/releases/download/v2.2/winfsp-${WINFSP_VERSION}.msi"
WINFSP_SHA256="36ce01f9eedbbe6842b7fb4bedc79d7d4f71983e8aceb6877b46a07b331c7e19"

REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
HERE="$REPO/installer/windows"
STAGE="$DIST/installer-staging"

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then sha256sum "$1" | cut -d' ' -f1
  else shasum -a 256 "$1" | cut -d' ' -f1; fi
}

echo "==> Staging the installer for $VERSION in $STAGE"
rm -rf "$STAGE"
mkdir -p "$STAGE/winfsp" "$STAGE/appx" "$DIST"

# The window is the Rust binary; package-windows gives it the same name.
MISSING=0
copy_exe() {
  local src="$1" dst="$2"
  if [ -f "$src" ]; then cp "$src" "$STAGE/$dst"
  else echo "  missing: $src" >&2; MISSING=$((MISSING + 1)); fi
}
copy_exe "$REPO/rust/target/release/keibidrop-rust.exe" keibidrop.exe
copy_exe "$REPO/kd.exe" kd.exe
copy_exe "$REPO/keibidrop-cli.exe" keibidrop-cli.exe
copy_exe "$REPO/kdmcp.exe" kdmcp.exe
copy_exe "$REPO/kdlink.exe" kdlink.exe
# Windows 11's first-level Explorer entry: the DLL, signed with the
# executables, and the sparse package, packed after that and signed too.
copy_exe "$REPO/rust/target/release/keibidrop_explorer_command.dll" appx/keibidrop_explorer_command.dll
copy_exe "$DIST/keibidrop-explorer-menu.msix" appx/keibidrop-explorer-menu.msix
if [ "$MISSING" -gt 0 ] && [ "$STAGE_ONLY" -eq 0 ]; then
  echo "$MISSING file(s) missing; build them first (make build-rust-windows build-explorer-command build-cli build-kd build-kdmcp build-kdlink, then make package-explorer-menu)" >&2
  exit 1
fi

cp "$REPO/LICENSE" "$REPO/LICENSING.md" "$REPO/README.md" "$STAGE/"
cp "$HERE/THIRD-PARTY.txt" "$STAGE/"
cp "$HERE/installed-by-setup" "$STAGE/"
cp "$HERE/winfsp/License.txt" "$STAGE/winfsp/License.txt"
cp "$REPO/assets/icons/keibidrop.ico" "$STAGE/"

MSI="$DIST/winfsp-${WINFSP_VERSION}.msi"
if [ ! -f "$MSI" ]; then
  echo "==> Downloading WinFsp ${WINFSP_VERSION}"
  curl -fsSL -o "$MSI" "$WINFSP_URL"
fi
GOT="$(sha256_of "$MSI")"
if [ "$GOT" != "$WINFSP_SHA256" ]; then
  echo "WinFsp MSI hash mismatch: got $GOT, want $WINFSP_SHA256; delete $MSI and retry" >&2
  exit 1
fi
echo "==> WinFsp ${WINFSP_VERSION} MSI verified ($GOT)"
cp "$MSI" "$STAGE/"

# envsubst takes the variable NAMES, so the single quotes are meant.
# shellcheck disable=SC2016
VERSION="$VERSION" VERSION_NUMERIC="$NUMERIC" WINFSP_VERSION="$WINFSP_VERSION" \
  envsubst '$VERSION$VERSION_NUMERIC$WINFSP_VERSION' < "$HERE/keibidrop.iss.tmpl" > "$STAGE/keibidrop.iss"
# shellcheck disable=SC2016
if grep -n '\${' "$STAGE/keibidrop.iss"; then
  echo "a placeholder in keibidrop.iss was not filled" >&2
  exit 1
fi

if [ "$STAGE_ONLY" -eq 1 ]; then
  echo "==> Staged only (--stage-only). Contents:"
  ls -l "$STAGE" "$STAGE/winfsp"
  exit 0
fi

ISCC="${ISCC:-}"
if [ -z "$ISCC" ]; then
  for c in "/c/Program Files (x86)/Inno Setup 6/ISCC.exe" "/c/Program Files/Inno Setup 6/ISCC.exe"; do
    [ -f "$c" ] && ISCC="$c" && break
  done
fi
[ -n "$ISCC" ] || { echo "ISCC.exe not found: choco install innosetup, or set ISCC" >&2; exit 1; }

winpath() { if command -v cygpath >/dev/null 2>&1; then cygpath -w "$1"; else printf '%s' "$1"; fi; }
echo "==> ISCC"
# Git Bash rewrites arguments that look like POSIX paths, "/O<dir>" among them,
# and ISCC then stops on a mangled script name. The two variables turn that
# conversion off for this one call.
MSYS_NO_PATHCONV=1 MSYS2_ARG_CONV_EXCL='*' \
  "$ISCC" /Q "/O$(winpath "$(cd "$DIST" && pwd)")" "$(winpath "$(cd "$STAGE" && pwd)/keibidrop.iss")"

OUT="$DIST/keibidrop-${VERSION}-windows-amd64-setup.exe"
test -f "$OUT" || { echo "ISCC produced no $OUT" >&2; exit 1; }
rm -rf "$STAGE"
echo "==> Created $OUT ($(sha256_of "$OUT"))"
