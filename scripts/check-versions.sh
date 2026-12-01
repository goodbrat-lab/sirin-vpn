#!/usr/bin/env bash
# Verifies that all component versions match the root VERSION file.
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
EXPECTED="$(tr -d '[:space:]' < "$ROOT_DIR/VERSION")"

if [ -z "$EXPECTED" ]; then
  echo "ERROR: Root VERSION file is empty" >&2
  exit 1
fi

fail=0
check_file() {
  local rel="$1"
  local pattern="$2"
  local file="$ROOT_DIR/$rel"
  if [ ! -f "$file" ]; then
    echo "ERROR: Missing versioned file: $rel" >&2
    fail=1
    return
  fi
  if ! grep -Fq "$pattern" "$file"; then
    echo "ERROR: Version mismatch in $rel (expected '$pattern')" >&2
    fail=1
  fi
}

check_file "apps/desktop/updater.go" "DesktopVersion = \"$EXPECTED\""
check_file "apps/desktop/wails.json" "\"productVersion\": \"$EXPECTED\""
check_file "apps/desktop/build/windows/info.json" "\"ProductVersion\": \"$EXPECTED\""
check_file "apps/desktop/build/windows/installer.iss" "#define MyAppVersion \"$EXPECTED\""
check_file "apps/desktop/frontend/index.html" "Версия: $EXPECTED"
check_file "apps/router/main.go" "Version = \"$EXPECTED\""
check_file "apps/router/packager/main.go" "\"$EXPECTED\""
check_file "apps/router/luci-app-sirin/root/usr/libexec/rpcd/sirin" "VERSION=\"$EXPECTED\""
check_file "apps/router/luci-app-sirin/htdocs/luci-static/resources/view/sirin/overview.js" "'$EXPECTED'"
check_file "apps/router/openwrt/sirin-client/Makefile" "PKG_VERSION:=$EXPECTED"
check_file "apps/router/openwrt/luci-app-sirin/Makefile" "PKG_VERSION:=$EXPECTED"
check_file "apps/android/app/build.gradle.kts" "versionName = \"$EXPECTED\""

if [ "$fail" -ne 0 ]; then
  exit 1
fi

echo "OK: All components synchronized to version $EXPECTED"
