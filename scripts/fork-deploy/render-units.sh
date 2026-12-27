#!/usr/bin/env bash
# Render systemd user units for a fork stage and (optionally) a dedicated Chrome CDP unit.
set -euo pipefail

PREFIX="$HOME/.local/opt/alma-fork"
DATA_DIR="$HOME/.local/share/alma-fork"
PORT=23011
OUT_DIR="$HOME/.config/systemd/user"
CHROME_UNIT=1
CHROME_PROFILE="$HOME/.openclaw/browser/openclaw/user-data"
CHROME_BIN="/opt/google/chrome/chrome"
CHROME_PORT=18800
EXTRA_PATH=""

while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) PREFIX="${2:-}"; shift 2 ;;
    --data-dir) DATA_DIR="${2:-}"; shift 2 ;;
    --port) PORT="${2:-}"; shift 2 ;;
    --out-dir) OUT_DIR="${2:-}"; shift 2 ;;
    --no-chrome) CHROME_UNIT=0; shift ;;
    --chrome-profile) CHROME_PROFILE="${2:-}"; shift 2 ;;
    --chrome-bin) CHROME_BIN="${2:-}"; shift 2 ;;
    --chrome-port) CHROME_PORT="${2:-}"; shift 2 ;;
    --extra-path) EXTRA_PATH="${2:-}"; shift 2 ;;
    *) echo "unknown arg $1" >&2; exit 2 ;;
  esac
done

mkdir -p "$OUT_DIR" "$DATA_DIR/server/versions"

PATH_VALUE="$PREFIX/bin:/usr/bin:$HOME/.local/bin:/usr/local/bin:/bin"
if [ -n "$EXTRA_PATH" ]; then
  PATH_VALUE="$PATH_VALUE:$EXTRA_PATH"
fi

cat > "$OUT_DIR/alma-fork.service" <<EOF
[Unit]
Description=Alma fork server on 127.0.0.1:$PORT
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%h
ExecStart=$PREFIX/go/alma-server serve --port $PORT --data-dir $DATA_DIR
Environment=ALMA_PORT=$PORT
Environment=ALMA_DATA_DIR=$DATA_DIR
Environment=ALMA_NODE_BIN=$PREFIX/runtime/node
Environment=ALMA_NODE_SERVER=$PREFIX/lib/server.mjs
Environment=ALMA_RESOURCES_PATH=$PREFIX/resources
Environment=ALMA_WEB_DIR=$PREFIX/resources/web
Environment=ALMA_AUTO_UPDATE=0
Environment=ALMA_SERVER_VERSIONS=$DATA_DIR/server/versions
Environment=ALMA_SANDBOX_MODE=bwrap
Environment=ALMA_SANDBOX_BWRAP=/usr/bin/bwrap
Environment=ALMA_TOOL_APPROVAL=ask
Environment=PATH=$PATH_VALUE
Restart=on-failure
RestartSec=5
LimitNOFILE=65536
TimeoutStopSec=25

[Install]
WantedBy=default.target
EOF

if [ "$CHROME_UNIT" -eq 1 ]; then
  cat > "$OUT_DIR/chrome-cdp-$CHROME_PORT.service" <<EOF
[Unit]
Description=Headless Chrome for CDP $CHROME_PORT
After=network-online.target

[Service]
Type=simple
ExecStart=$CHROME_BIN --user-data-dir=$CHROME_PROFILE --remote-debugging-port=$CHROME_PORT --no-sandbox --disable-dev-shm-usage --headless=new --disable-gpu --password-store=basic --use-mock-keychain --no-first-run --no-default-browser-check --disable-features=Translate,TranslateUI --window-size=1920,1080 --hide-scrollbars about:blank
Restart=on-failure
RestartSec=5
TimeoutStopSec=15

[Install]
WantedBy=default.target
EOF
fi

echo "UNITS_RENDERED=$OUT_DIR"
