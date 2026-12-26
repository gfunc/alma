#!/bin/sh
# alma-sandbox-shell is the shell herdr-core starts when its config says
# `shell = ["/abs/path/alma-sandbox-shell.sh", "/bin/bash", "--login"]`: that
# shell runs inside the bwrap sandbox Alma's Bash runs in. The mounts are
# Wrap's (server-go/internal/sandbox/sandbox.go), and TestHerdrWrapperScript
# in that package keeps this file equal to it. Without an executable bwrap it
# exits 127 and starts no shell: a bare shell is not a fallback.
#
# ALMA_SANDBOX_BWRAP names bwrap (default /usr/bin/bwrap). The first argument
# is the shell (default /bin/bash) and the rest are its arguments.
set -eu

BWRAP="${ALMA_SANDBOX_BWRAP:-/usr/bin/bwrap}"
if [ ! -f "$BWRAP" ] || [ ! -x "$BWRAP" ]; then
	echo "alma-sandbox-shell: bwrap is not executable at $BWRAP; not starting a shell outside the sandbox" >&2
	exit 127
fi

if [ "$#" -eq 0 ]; then
	set -- /bin/bash
fi
# The shell and its arguments come last; $@ builds the mounts in between.
argc=$#
i=0
while [ "$i" -lt "$argc" ]; do
	i=$((i + 1))
	eval "arg_$i=\$1"
	shift
done

set -- --new-session --die-with-parent --unshare-pid --ro-bind / / --proc /proc --dev /dev --tmpfs /tmp

HOME_DIR="${HOME:-}"
PANE_DIR="${PWD:-}"
case "$PANE_DIR" in
	/|/tmp|"$HOME_DIR") ;;
	*) [ -d "$PANE_DIR" ] && set -- "$@" --bind "$PANE_DIR" "$PANE_DIR" ;;
esac
for d in "$HOME_DIR/Projects" "$HOME_DIR/.cache" "$HOME_DIR/.qwenpaw/workspaces/default/bilibili"; do
	[ -d "$d" ] && set -- "$@" --bind "$d" "$d"
done
for d in "$HOME_DIR/.ssh" "$HOME_DIR/.config/gh"; do
	[ -e "$d" ] && set -- "$@" --ro-bind "$d" "$d"
done
f=/run/docker.sock
[ -e "$f" ] && [ ! -d "$f" ] && set -- "$@" --ro-bind /dev/null "$f"
if [ ! -L /var/run ]; then
	f=/var/run/docker.sock
	[ -e "$f" ] && [ ! -d "$f" ] && set -- "$@" --ro-bind /dev/null "$f"
fi
for f in "$HOME_DIR/.qwenpaw/workspaces/default/credentials.yaml" "$HOME_DIR/.qwenpaw/workspaces/default/agent.json"; do
	[ -e "$f" ] && [ ! -d "$f" ] && set -- "$@" --ro-bind /dev/null "$f"
done
for d in "$HOME_DIR/.gnupg" "$HOME_DIR/.aws" "$HOME_DIR/.openclaw" "$HOME_DIR/.openviking" "$HOME_DIR/.local/share/keyrings"; do
	[ -d "$d" ] && set -- "$@" --tmpfs "$d"
done

set -- "$@" --
i=0
while [ "$i" -lt "$argc" ]; do
	i=$((i + 1))
	eval "set -- \"\$@\" \"\$arg_$i\""
done
exec "$BWRAP" "$@"
