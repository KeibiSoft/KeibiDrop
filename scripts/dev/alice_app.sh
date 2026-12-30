#!/usr/bin/env bash
# Wraps the current desktop build as ~/Applications/KeibiDrop-dev.app with
# Alice's settings (those of make run-alice) and registers it with Launch
# Services. macOS sends the Finder's "Send with KeibiDrop" and kd:// links
# only to an app bundle, never to the bare binary make run-alice starts.
#
# Run it through make run-alice-app: it builds first, this script signs and
# registers the app, and make starts it.
# Do not run make run-alice at the same time: both use Alice's config folder,
# so the second start hands over to the first and leaves.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/../.." && pwd)"
BIN="$ROOT/rust/target/release/keibidrop-rust"
APP="$HOME/Applications/KeibiDrop-dev.app"
LSREGISTER=/System/Library/Frameworks/CoreServices.framework/Frameworks/LaunchServices.framework/Support/lsregister
PBS=/System/Library/CoreServices/pbs

if [ ! -x "$BIN" ]; then
  echo "No build at $BIN. Run make build-rust first." >&2
  exit 1
fi

# A running Alice still holds the old binary: stop her first, so the start
# below runs the new build. Only this bundle's own executable matches.
EXE="$APP/Contents/MacOS/keibidrop"
if pgrep -f "^$EXE" >/dev/null; then
  echo "Stopping the running KeibiDrop-dev to replace it"
  pkill -TERM -f "^$EXE" || true
  for _ in $(seq 1 20); do
    pgrep -f "^$EXE" >/dev/null || break
    sleep 0.5
  done
fi

mkdir -p "$ROOT/SaveAlice" "$ROOT/MountAlice" "$APP/Contents/MacOS" "$APP/Contents/Resources"

# The binary is the main executable: macOS refuses notifications to a bundle
# whose executable is a shell script.
cp "$BIN" "$APP/Contents/MacOS/keibidrop"
cp "$ROOT/assets/icons/keibidrop.icns" "$APP/Contents/Resources/keibidrop.icns"
sed 's/VERSION_PLACEHOLDER/0.6.0/g' "$ROOT/assets/Info.plist.tmpl" > "$APP/Contents/Info.plist"

# A bundle starts in /, so every path is absolute (make run-alice uses paths
# relative to the repository).
ENV_JSON=$(printf '{"KEIBIDROP_CONFIG_DIR":"%s","TO_MOUNT_PATH":"%s","TO_SAVE_PATH":"%s","KEIBIDROP_RELAY":"%s","BRIDGE_ADDR":"%s","INBOUND_PORT":"26001","OUTBOUND_PORT":"26002","NO_FUSE":"%s","LOG_FILE":"%s"}' \
  "$HOME/.config/keibidrop-alice" \
  "$ROOT/MountAlice" \
  "$ROOT/SaveAlice" \
  "${KEIBIDROP_RELAY:-https://keibidroprelay.keibisoft.com/}" \
  "${BRIDGE_ADDR:-bridge.keibisoft.com:26600}" \
  "${NO_FUSE-1}" \
  "$ROOT/Log_Alice.txt")
plutil -replace LSEnvironment -json "$ENV_JSON" "$APP/Contents/Info.plist"
# With it set, the app shows the chip that switches the old and the new view.
plutil -replace LSEnvironment.KEIBIDROP_VIEW -string "${KEIBIDROP_VIEW:-new}" "$APP/Contents/Info.plist"

# Sign as the app people get is signed (Developer ID, hardened runtime, the
# release entitlements) when that key is in the keychain, so the right-click
# and kd:// links behave as they will for them; otherwise ad hoc.
# CODESIGN_IDENTITY picks another identity; CODESIGN_IDENTITY=- signs ad hoc.
IDENTITY="${CODESIGN_IDENTITY:-$(security find-identity -v -p codesigning 2>/dev/null |
  sed -n 's/.*"\(Developer ID Application: KEIBISOFT[^"]*\)".*/\1/p' | head -1)}"
if [ -n "$IDENTITY" ] && [ "$IDENTITY" != "-" ]; then
  codesign --force --options runtime --entitlements "$ROOT/packaging/macos/KeibiDrop.entitlements" \
    --timestamp=none --sign "$IDENTITY" "$APP"
  SIGNED_BY="$IDENTITY"
else
  codesign --force --sign - "$APP"
  SIGNED_BY="an ad hoc signature"
fi
codesign --verify --deep --strict "$APP"
echo "Signed $APP with $SIGNED_BY"
"$LSREGISTER" -f "$APP"
"$PBS" -flush
"$PBS" -update

if "$PBS" -dump 2>/dev/null | grep -q "NSBundlePath = \"$APP\""; then
  echo "Registered $APP: the Finder's \"Send with KeibiDrop\" goes to it."
else
  echo "Registered $APP, but the Finder's services list does not show it yet." >&2
fi
