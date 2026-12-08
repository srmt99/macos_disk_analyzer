#!/bin/sh
# Builds "Disk Analyzer.app", the double-clickable form of the analyzer, in
# the folder above this one. Needs Go and the Xcode command line tools.
set -e
cd "$(dirname "$0")"

APP="../Disk Analyzer.app"
BIN="$APP/Contents/MacOS/disk-analyzer"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

# One program for Apple silicon and Intel Macs, for macOS 12 and later (the
# same floor as bundle/Info.plist; without it the app would only open on the
# macOS version it was built on). -trimpath keeps the folder names of the
# machine it is built on out of it.
export MACOSX_DEPLOYMENT_TARGET=12.0
export CGO_CFLAGS="-O2 -g -mmacosx-version-min=12.0"
export CGO_LDFLAGS="-O2 -g -mmacosx-version-min=12.0"
build() {
	CGO_ENABLED=1 GOOS=darwin GOARCH="$1" \
		go build -trimpath -buildvcs=false -ldflags="-s -w" -o "$BIN.$1" .
}
build arm64
build amd64
lipo -create -output "$BIN.new" "$BIN.arm64" "$BIN.amd64"
rm "$BIN.arm64" "$BIN.amd64"

cp bundle/Info.plist "$APP/Contents/Info.plist"
cp bundle/AppIcon.icns "$APP/Contents/Resources/AppIcon.icns"
mv "$BIN.new" "$BIN" # swapped in whole, so a copy that is running is not disturbed
# A local signature: macOS remembers the app's permissions by it.
codesign --force --sign - "$APP"
echo "Built Disk Analyzer.app"
