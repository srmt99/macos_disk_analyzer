#!/bin/sh
# Builds "Storage Analyzer.app", the double-clickable form of the analyzer,
# next to this script. Drag it to Applications if you like.
set -e
cd "$(dirname "$0")"

APP="Storage Analyzer.app"
go build -o storage-analyzer .
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"
cp storage-analyzer "$APP/Contents/MacOS/storage-analyzer"
cp app/Info.plist "$APP/Contents/Info.plist"
cp app/AppIcon.icns "$APP/Contents/Resources/AppIcon.icns"
# A local signature: macOS remembers the app's permissions by it.
codesign --force --sign - "$APP"
echo "Built $APP"
