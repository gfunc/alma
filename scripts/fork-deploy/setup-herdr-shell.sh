#!/usr/bin/env bash
set -euo pipefail

WRAPPER=""
CFG="$HOME/.config/herdr-core/config.toml"
BACKUP_DIR="$HOME/.local/state/alma-fork/herdr-shell-backup"
RESTORE="$HOME/.local/opt/alma-fork/bin/restore-herdr-shell.sh"

usage() {
  echo "usage: $0 --wrapper <abs path to alma-sandbox-shell> [--config <path>] [--backup-dir <dir>] [--restore-script <path>]" >&2
  exit 2
}

while [ $# -gt 0 ]; do
  case "$1" in
    --wrapper) WRAPPER="${2:-}"; shift 2 ;;
    --config) CFG="${2:-}"; shift 2 ;;
    --backup-dir) BACKUP_DIR="${2:-}"; shift 2 ;;
    --restore-script) RESTORE="${2:-}"; shift 2 ;;
    *) usage ;;
  esac
done

case "$WRAPPER" in /*) ;; *) echo "--wrapper must be an absolute path" >&2; exit 2 ;; esac
[ -f "$WRAPPER" ] && [ -x "$WRAPPER" ] || { echo "wrapper not executable: $WRAPPER" >&2; exit 1; }

mkdir -p "$(dirname "$CFG")" "$BACKUP_DIR" "$(dirname "$RESTORE")"

STATE="$BACKUP_DIR/state.env"
BAK="$BACKUP_DIR/config.toml.before"
if [ ! -f "$STATE" ]; then
  if [ -f "$CFG" ]; then
    cp -p "$CFG" "$BAK"
    HAD_FILE=1
  else
    HAD_FILE=0
  fi
  printf 'HAD_FILE=%s\n' "$HAD_FILE" > "$STATE"
  chmod 0600 "$STATE"
fi
. "$STATE"

cat > "$RESTORE" <<EOF
#!/usr/bin/env bash
set -euo pipefail
CFG="$CFG"
BAK="$BAK"
HAD_FILE=$HAD_FILE
if [ "\$HAD_FILE" = 1 ] && [ -f "\$BAK" ]; then
  cp -p "\$BAK" "\$CFG"
  echo "restored herdr config.toml from original backup"
else
  rm -f "\$CFG"
  echo "removed fork-added herdr config.toml (no prior config existed)"
fi
echo "Note: already-running herdr terminals stay in their old shell; new herdr terminals use default shell."
EOF
chmod 0755 "$RESTORE"

/usr/bin/python3 - "$CFG" "$WRAPPER" <<'PY'
import sys, re, os
cfg, wrapper = sys.argv[1], sys.argv[2]
line = f'shell = ["{wrapper}", "/bin/bash", "--login"]'
raw = open(cfg).read() if os.path.exists(cfg) else ""
lines = raw.split("\n")
if lines and lines[-1] == "":
    lines.pop()
table_idx = next((i for i, ln in enumerate(lines) if re.match(r"^\s*\[", ln)), len(lines))
root = lines[:table_idx]
rest = lines[table_idx:]
shell_re = re.compile(r"^\s*shell\s*=")
matches = [i for i, ln in enumerate(root) if shell_re.match(ln)]
if matches:
    root[matches[0]] = line
    for extra in reversed(matches[1:]):
        root.pop(extra)
else:
    while root and not root[-1].strip():
        root.pop()
    root.append(line)
out = "\n".join(root + rest) + "\n"
tmp = cfg + ".tmp"
with open(tmp, "w") as f:
    f.write(out)
os.chmod(tmp, 0o600)
os.replace(tmp, cfg)
print(open(cfg).read(), end="")
PY

echo "restore script at $RESTORE"
