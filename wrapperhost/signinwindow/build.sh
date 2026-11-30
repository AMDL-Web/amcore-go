#!/bin/sh
# Build the ad-hoc signed loopback sign-in window for Apple silicon macOS.
set -eu

ROOT=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
APP="$ROOT/dist/Apple Music Sign-In.app"
CONTENTS="$APP/Contents"
SIGN_IDENTITY=${SIGN_IDENTITY:--}

if [ "$(uname -s)" != "Darwin" ] || [ "$(uname -m)" != "arm64" ]; then
	echo "the sign-in window builds only on macOS arm64" >&2
	exit 1
fi

mkdir -p "$CONTENTS/MacOS" "$CONTENTS/Resources"
install -m 644 "$ROOT/Info.plist" "$CONTENTS/Info.plist"
xcrun swiftc -O -parse-as-library -swift-version 5 -target arm64-apple-macos14.0 \
	"$ROOT/SignInWindow.swift" -o "$CONTENTS/MacOS/wrapper-signin"
chmod 755 "$CONTENTS/MacOS/wrapper-signin"
codesign --force --sign "$SIGN_IDENTITY" "$APP"
codesign --verify --deep --strict --verbose=2 "$APP"

echo "built $APP"
