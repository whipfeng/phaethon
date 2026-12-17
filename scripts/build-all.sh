#!/usr/bin/env bash
# Build signed phaethon packages for every supported platform.
#
# Usage: bash scripts/build-all.sh
#
# Version is always the exact `git describe --tags --match 'v*' --always --dirty`
# output; custom suffixes are rejected by build-pkg.sh on purpose.
#
# Windows 7 / Server 2008 R2 needs the Win7-compatible toolchain recorded in the
# local environment notes. Override it with GO_LEGACY_WIN7 if the path moves.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$REPO_ROOT"

if [ -f "$SCRIPT_DIR/.env" ]; then
    set -a
    # shellcheck disable=SC1091
    . "$SCRIPT_DIR/.env"
    set +a
fi

VERSION="$(git describe --tags --match 'v*' --always --dirty 2>/dev/null || echo dev)"
echo "=== phaethon build-all ==="
echo "version: $VERSION"

if [ -z "${GO_LEGACY_WIN7:-}" ]; then
    if [ -x "$HOME/go-legacy-win7/bin/go" ]; then
        GO_LEGACY_WIN7="$HOME/go-legacy-win7/bin/go"
    else
        GO_LEGACY_WIN7=/c/go-legacy-win7/bin/go.exe
    fi
fi
export GO_LEGACY_WIN7
if ! command -v "$GO_LEGACY_WIN7" >/dev/null 2>&1 && [ ! -f "$GO_LEGACY_WIN7" ]; then
    echo "error: GO_LEGACY_WIN7 not found: $GO_LEGACY_WIN7" >&2
    echo "       set GO_LEGACY_WIN7 to the Win7-compatible go binary" >&2
    exit 1
fi
echo "win7 go:  $GO_LEGACY_WIN7"

PLATFORMS=(linux darwin windows windows7)
for plat in "${PLATFORMS[@]}"; do
    echo
    echo "--- $plat ---"
    bash "$SCRIPT_DIR/build-pkg.sh" "$plat" amd64
    pkg="$REPO_ROOT/dist/${plat}-amd64/phaethon_${plat}_amd64_${VERSION}.pkg"
    if [ ! -f "$pkg" ]; then
        echo "error: expected package missing: $pkg" >&2
        exit 1
    fi
    echo "ok: $pkg"
done

echo
echo "=== all packages built ($VERSION) ==="
find "$REPO_ROOT/dist" -maxdepth 2 -name "phaethon_*_${VERSION}.pkg" -print | sort
