#!/usr/bin/env bash
# Update package manager formulas/configs after a GitHub release.
# Usage: ./scripts/update-packages.sh v0.2.0-beta.1
#
# Prerequisites:
#   - gh CLI authenticated
#   - SHA256SUMS file in the release
#   - homebrew-keibidrop repo cloned at ../homebrew-keibidrop

set -euo pipefail

TAG="${1:?Usage: $0 <tag> (e.g. v0.2.0-beta.1)}"
VERSION="${TAG#v}"

# Every repo path below resolves from the script, not from the caller's
# directory. Run from anywhere with SITE_DIR set and the README still moves.
REPO="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
# The Homebrew tap, choco/, installer/, dist/ and snap/ are named relative to
# the repo root further down, so the script goes there first.
cd "$REPO"

sedi() { local expr="$1"; shift; sed -i '' "$expr" "$@" 2>/dev/null || sed -i "$expr" "$@"; }

echo "==> Updating packages for $TAG (version $VERSION)"

# Download SHA256SUMS from the release
SUMS=$(gh release view "$TAG" --json assets -q '.assets[] | select(.name == "SHA256SUMS") | .url' 2>/dev/null || true)
if [ -z "$SUMS" ]; then
  echo "Downloading SHA256SUMS from release..."
  gh release download "$TAG" -p "SHA256SUMS" -D /tmp/
else
  curl -sL "$SUMS" -o /tmp/SHA256SUMS
fi

get_sha() {
  local pattern="$1"
  grep "$pattern" /tmp/SHA256SUMS | awk '{print $1}' || echo "NOT_FOUND"
}

SHA_DARWIN_ARM64=$(get_sha "darwin-arm64.tar.gz")
SHA_DARWIN_AMD64=$(get_sha "darwin-amd64.tar.gz")
SHA_LINUX_AMD64=$(get_sha "linux-amd64.tar.gz")
SHA_WINDOWS_AMD64=$(get_sha "windows-amd64.zip")
# The installer is the primary Windows download: Chocolatey and winget point at
# it, and the zip stays for the bare files.
SHA_WINDOWS_SETUP=$(get_sha "windows-amd64-setup.exe")

echo "  darwin-arm64:  $SHA_DARWIN_ARM64"
echo "  darwin-amd64:  $SHA_DARWIN_AMD64"
echo "  linux-amd64:   $SHA_LINUX_AMD64"
echo "  windows-amd64: $SHA_WINDOWS_AMD64 (zip)"
echo "  windows-setup: $SHA_WINDOWS_SETUP (installer)"

# Chocolatey and winget download the installer, so a release without it stops
# here, before any file changes.
if [ "$SHA_WINDOWS_SETUP" = "NOT_FOUND" ] || [ -z "$SHA_WINDOWS_SETUP" ]; then
  echo "  ABORT: no windows-amd64-setup.exe in SHA256SUMS; Chocolatey and winget download the installer. Nothing was changed."
  exit 1
fi

# ── Homebrew ──────────────────────────────────────────────
BREW_FORMULA="../homebrew-keibidrop/Formula/keibidrop.rb"
if [ -f "$BREW_FORMULA" ]; then
  echo "==> Updating Homebrew formula..."
  for sha in "$SHA_DARWIN_ARM64" "$SHA_DARWIN_AMD64" "$SHA_LINUX_AMD64"; do
    if [ "$sha" = "NOT_FOUND" ] || [ -z "$sha" ]; then
      echo "  ABORT: a checksum is missing from SHA256SUMS; formula left untouched"
      exit 1
    fi
  done
  # Each url line names its platform; the sha256 on the line after it belongs
  # to that url. The old placeholder rewrite only worked on the first fill and
  # left every later release with the previous hashes (v0.4.5, set by hand).
  awk -v arm="$SHA_DARWIN_ARM64" -v amd="$SHA_DARWIN_AMD64" -v lin="$SHA_LINUX_AMD64" -v ver="$VERSION" '
    /^[[:space:]]*version "/ { sub(/version "[^"]*"/, "version \"" ver "\"") }
    /darwin-arm64\.tar\.gz/ { want = arm }
    /darwin-amd64\.tar\.gz/ { want = amd }
    /linux-amd64\.tar\.gz/  { want = lin }
    /^[[:space:]]*sha256 "/ && want != "" { sub(/sha256 "[^"]*"/, "sha256 \"" want "\""); want = "" }
    { print }
  ' "$BREW_FORMULA" > "$BREW_FORMULA.tmp" && mv "$BREW_FORMULA.tmp" "$BREW_FORMULA"
  echo "  Updated $BREW_FORMULA"
  echo "  Remember to: cd ../homebrew-keibidrop && git commit -am 'Update to $VERSION' && git push"
else
  echo "  SKIP: $BREW_FORMULA not found"
fi

# ── Chocolatey ────────────────────────────────────────────
echo "==> Updating Chocolatey package..."
mkdir -p dist/choco/tools
VERSION="$VERSION" envsubst '$VERSION' < choco/keibidrop.nuspec.tmpl > dist/choco/keibidrop.nuspec
TAG="$TAG" SEMVER="$VERSION" SHA256="$SHA_WINDOWS_SETUP" envsubst '$TAG$SEMVER$SHA256' < choco/tools/chocolateyinstall.ps1.tmpl > dist/choco/tools/chocolateyinstall.ps1
cp choco/tools/chocolateyuninstall.ps1 dist/choco/tools/
echo "  Generated dist/choco/"
echo "  To publish: gh workflow run chocolatey.yml -f tag=$TAG   (or: cd dist/choco && choco pack && choco push keibidrop.$VERSION.nupkg --source https://push.chocolatey.org/)"

# ── winget ────────────────────────────────────────────────
# The manifests for the installer form of the package. They go into a branch
# of the winget-pkgs fork under manifests/k/KeibiSoft/KeibiDrop/$VERSION/.
echo "==> Generating winget manifests..."
mkdir -p "dist/winget/$VERSION"
SHA256_UPPER=$(printf '%s' "$SHA_WINDOWS_SETUP" | tr 'a-f' 'A-F')
RELEASE_DATE=$(gh release view "$TAG" --json publishedAt -q '.publishedAt' 2>/dev/null | cut -c1-10)
RELEASE_DATE="${RELEASE_DATE:-$(date +%F)}"
for t in installer/windows/winget/*.tmpl; do
  VERSION="$VERSION" SHA256_UPPER="$SHA256_UPPER" RELEASE_DATE="$RELEASE_DATE" \
    envsubst '$VERSION$SHA256_UPPER$RELEASE_DATE' < "$t" > "dist/winget/$VERSION/$(basename "$t" .tmpl)"
done
echo "  Generated dist/winget/$VERSION/ (copy into winget-pkgs, then: winget validate, wingetcreate submit or a PR)"

# ── Snap ──────────────────────────────────────────────────
echo "==> Updating Snap..."
sed -i '' "s/version: '.*'/version: '$VERSION'/" snap/snapcraft.yaml 2>/dev/null || \
sed -i "s/version: '.*'/version: '$VERSION'/" snap/snapcraft.yaml
echo "  Updated snap/snapcraft.yaml"
echo "  The release workflow uploads it to the Snap Store"

# ── Version literals in the tree ──────────────────────────
# make and the release workflow stamp the version from the tag. These three
# files hold it as text, so they move here and a plain go build, cargo
# metadata and the tree itself all say the released version.
echo "==> Updating version literals..."
sedi "s/^\tVersion    = \"[^\"]*\"/\tVersion    = \"$VERSION\"/" "$REPO/pkg/logic/common/ascii_art.go"
perl -0pi -e 's/^version = "[^"]*"/version = "'"$VERSION"'"/m' "$REPO/rust/Cargo.toml"
perl -0pi -e 's/(name = "keibidrop-rust"\nversion = ")[^"]*"/${1}'"$VERSION"'"/' "$REPO/rust/Cargo.lock"
echo "  Updated pkg/logic/common/ascii_art.go, rust/Cargo.toml, rust/Cargo.lock"

# ── keibidrop.com and README ──────────────────────────────
# The download buttons carry versioned asset URLs (no stable aliases yet), so
# every page with buttons, the README and latest-version.txt move together.
# latest-version.txt drives the in-app update notice: it changes only here,
# after the release assets exist.
SITE="${SITE_DIR:-$REPO/../../KeibiSoft/keibidrop.com}"
if [ -f "$SITE/latest-version.txt" ]; then
  PREV=$(tr -d '[:space:]' < "$SITE/latest-version.txt")
  echo "==> Updating keibidrop.com and README from $PREV to $VERSION..."
  # One list for the bump and for the check below. A page is included only if
  # it exists, so a page added later does not abort the run.
  VERSIONED=()
  for f in "$SITE"/index.html "$SITE"/install.html "$SITE"/how-to-use.html \
           "$SITE"/join.html "$SITE"/guides/*.html "$REPO/README.md"; do
    [ -f "$f" ] && VERSIONED+=("$f")
  done
  for f in "${VERSIONED[@]}"; do
    sedi "s#/v$PREV/#/v$VERSION/#g; s#keibidrop-$PREV-#keibidrop-$VERSION-#g; s#keibidrop_${PREV}_#keibidrop_${VERSION}_#g" "$f"
  done
  sedi "s/\"softwareVersion\": \"$PREV\"/\"softwareVersion\": \"$VERSION\"/" "$SITE/index.html"
  if grep -q "darwin-amd64.dmg" /tmp/SHA256SUMS; then
    sedi "s/darwin-amd64\.tar\.gz/darwin-amd64.dmg/g" "$SITE/install.html"
    echo "  Intel Mac line now points at the DMG"
  fi
  # A file that was not at PREV takes no substitution and used to drift away
  # silently, one release at a time. Name it instead. README.md sat at 0.4.6
  # through the whole of 0.4.7 that way.
  STALE=""
  for f in "${VERSIONED[@]}"; do
    others=$(grep -oE "releases/download/v[0-9]+\.[0-9]+\.[0-9]+" "$f" |
             sed "s#releases/download/v##" | sort -u | grep -v "^$VERSION\$" || true)
    if [ -n "$others" ]; then
      STALE="$STALE $f($(echo "$others" | tr '\n' ',' | sed 's/,$//'))"
    fi
  done
  if [ -n "$STALE" ]; then
    echo "  CHECK BY HAND, a download link does not name $VERSION:$STALE"
  fi

  printf '%s\n' "$VERSION" > "$SITE/latest-version.txt"
  echo "  Updated ${#VERSIONED[@]} versioned files (site pages + README), softwareVersion, latest-version.txt"
  echo "  By hand: the $VERSION entry on $SITE/docs/releases.html (and its meta description), then cd $SITE/.. && make push-kd && make indexnow SINCE=$(date +%F)"
else
  echo "  SKIP: site not found at $SITE (set SITE_DIR)"
fi

echo ""
echo "==> Done. Review changes, then commit and publish."
echo "  Still by hand: apt (reprepro), Homebrew push. Chocolatey, the snap and the MCP registry go out from the release workflow."
