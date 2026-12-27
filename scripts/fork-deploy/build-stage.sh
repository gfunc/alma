#!/usr/bin/env bash
# Build a self-contained alma-server fork stage from an official base package layout.
# Overlays freshly built Go binary, JS bundles, web UI and skills without rebuilding
# prebuilt native modules (which belong to the base runtime/node ABI).
set -euo pipefail

REPO=""
BASE_STAGE=""
PREFIX="$HOME/.local/opt/alma-fork"
RUN_BUILDS=1
GO_BIN="${GO_BIN:-}"
COREPACK_BIN="${COREPACK_BIN:-corepack}"
BUILD_VERSION=""

usage() {
  echo "usage: $0 --repo <worktree> --base-stage <extracted official alma-server dir> [--prefix <dir>] [--skip-build] [--go <bin>] [--corepack <bin>] [--version <x.y.z>]" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
    --repo) REPO="${2:-}"; shift 2 ;;
    --base-stage) BASE_STAGE="${2:-}"; shift 2 ;;
    --prefix) PREFIX="${2:-}"; shift 2 ;;
    --skip-build) RUN_BUILDS=0; shift ;;
    --go) GO_BIN="${2:-}"; shift 2 ;;
    --corepack) COREPACK_BIN="${2:-}"; shift 2 ;;
    --version) BUILD_VERSION="${2:-}"; shift 2 ;;
    *) usage ;;
  esac
done

[ -n "$REPO" ] && [ -n "$BASE_STAGE" ] || usage
[ -f "$BASE_STAGE/runtime/node" ] || { echo "base stage missing runtime/node: $BASE_STAGE" >&2; exit 1; }
[ -d "$BASE_STAGE/lib/node_modules" ] || { echo "base stage missing lib/node_modules: $BASE_STAGE" >&2; exit 1; }

if [ -z "$GO_BIN" ]; then
  GO_BIN="$(command -v go || true)"
fi
[ -n "$GO_BIN" ] && [ -x "$GO_BIN" ] || { echo "go binary not found; pass --go <abs path>" >&2; exit 1; }
if [ -z "$BUILD_VERSION" ] && [ -f "$BASE_STAGE/VERSION" ]; then
  BUILD_VERSION="$(tr -d ' \r\n' < "$BASE_STAGE/VERSION")"
fi

if [ "$RUN_BUILDS" -eq 1 ]; then
  (cd "$REPO" && "$COREPACK_BIN" pnpm build:server && "$COREPACK_BIN" pnpm build:tui && "$COREPACK_BIN" pnpm build:web)
fi

STAGE_PARENT="$(dirname "$PREFIX")"
STAGE_TMP="$STAGE_PARENT/.$(basename "$PREFIX").next.$$"
mkdir -p "$STAGE_PARENT"
rm -rf "$STAGE_TMP"
cp -a "$BASE_STAGE" "$STAGE_TMP"

mkdir -p "$STAGE_TMP/lib" "$STAGE_TMP/go" "$STAGE_TMP/bin"
cp -f "$REPO/bin/server.mjs" "$STAGE_TMP/lib/server.mjs"
cp -f "$REPO/bin/tui.mjs" "$STAGE_TMP/lib/tui.mjs"
for f in "$REPO"/bin/*.worker.js; do
  [ -f "$f" ] && cp -f "$f" "$STAGE_TMP/lib/$(basename "$f")"
done

rm -rf "$STAGE_TMP/resources/web" "$STAGE_TMP/resources/bundled-skills"
cp -a "$REPO/desktop-native/build/web" "$STAGE_TMP/resources/web"
cp -a "$REPO/electron/skills/bundled" "$STAGE_TMP/resources/bundled-skills"
cp -f "$REPO/bin/alma" "$STAGE_TMP/resources/cli/alma"
chmod 0755 "$STAGE_TMP/resources/cli/alma"

GO_PKG_DIR="$(cd "$REPO/server-go" && pwd)"
GO_TMP_OUT="$STAGE_TMP/go/alma-server.new"
LDFLAGS="-s -w"
if [ -n "$BUILD_VERSION" ]; then
  LDFLAGS="$LDFLAGS -X main.buildVersion=$BUILD_VERSION"
fi
(cd "$GO_PKG_DIR" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 "$GO_BIN" build -trimpath -ldflags="$LDFLAGS" -o "$GO_TMP_OUT" ./cmd/alma-server)
mv -f "$GO_TMP_OUT" "$STAGE_TMP/go/alma-server"
chmod 0755 "$STAGE_TMP/go/alma-server"

cp -f "$REPO/scripts/sandbox/alma-sandbox-shell.sh" "$STAGE_TMP/bin/alma-sandbox-shell"
chmod 0755 "$STAGE_TMP/bin/alma-sandbox-shell"
ln -sf ../resources/cli/alma "$STAGE_TMP/bin/alma"

(cd "$STAGE_TMP/lib" && "$STAGE_TMP/runtime/node" -e "require('better-sqlite3'); require('node-pty'); console.log('stage natives load OK under', process.version);")

if [ -e "$PREFIX" ]; then
  BACKUP="$STAGE_PARENT/.$(basename "$PREFIX").bak.$(date +%Y%m%d%H%M%S)"
  mv "$PREFIX" "$BACKUP"
  echo "previous stage moved to $BACKUP"
fi
mv "$STAGE_TMP" "$PREFIX"
echo "STAGE_DEPLOYED=$PREFIX"
