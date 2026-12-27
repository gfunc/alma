#!/bin/bash
set -euo pipefail

BWRAP="${ALMA_SANDBOX_BWRAP:-/usr/bin/bwrap}"
case "$BWRAP" in
	/*) ;;
	*)
		echo "alma-sandbox-shell: bwrap path must be absolute: $BWRAP" >&2
		exit 127
		;;
esac
if [ ! -f "$BWRAP" ] || [ ! -x "$BWRAP" ]; then
	echo "alma-sandbox-shell: bwrap is not executable at $BWRAP; not starting a shell outside the sandbox" >&2
	exit 127
fi

shell_args=("$@")
if [ "${#shell_args[@]}" -eq 0 ]; then
	shell_args=(/bin/bash)
fi

HOME_DIR="${HOME:-}"
SANDBOX_CODEX_HOME=""
if [ -n "$HOME_DIR" ]; then
	SANDBOX_CODEX_HOME="$HOME_DIR/.cache/alma-sandbox/codex-home"
	mkdir -p "$SANDBOX_CODEX_HOME" 2>/dev/null || true
	cfg_src="$HOME_DIR/.codex/config.toml"
	cfg_dst="$SANDBOX_CODEX_HOME/config.toml"
	if [ -f "$cfg_src" ] && [ ! -L "$cfg_src" ] && [ ! -s "$cfg_dst" ] && [ -d "$SANDBOX_CODEX_HOME" ] && [ -w "$SANDBOX_CODEX_HOME" ]; then
		cfg_tmp="$SANDBOX_CODEX_HOME/.config.toml.copy.$$"
		if ( set -C; cat "$cfg_src" > "$cfg_tmp" ) 2>/dev/null; then
			chmod 0600 "$cfg_tmp" 2>/dev/null || true
			mv -f "$cfg_tmp" "$cfg_dst" 2>/dev/null || rm -f "$cfg_tmp"
		else
			rm -f "$cfg_tmp"
		fi
	fi
fi
HOME_PHYS=""
if [ -n "$HOME_DIR" ] && [ -d "$HOME_DIR" ]; then
	HOME_PHYS="$(cd -- "$HOME_DIR" 2>/dev/null && pwd -P || true)"
fi
BILI_PHYS=""
if bili_dir="${HOME_DIR}/.qwenpaw/workspaces/default/bilibili"; [ -d "$bili_dir" ]; then
	BILI_PHYS="$(cd -- "$bili_dir" 2>/dev/null && pwd -P || true)"
fi
BWRAP_DIR="${BWRAP%/*}"
if [ -z "$BWRAP_DIR" ]; then
	BWRAP_DIR="/"
fi
LAUNCHER_DIR="$(cd -- "$BWRAP_DIR" 2>/dev/null && pwd -P || printf '%s' "$BWRAP_DIR")"

is_protected_phys() {
	local phys="$1"
	case "$phys" in
		/|/tmp|/etc|/usr|/usr/bin|/usr/sbin|/usr/lib|/usr/lib64|/bin|/sbin|/lib|/lib64|/boot|/proc|/sys|/dev|/run|/var) return 0 ;;
	esac
	if [ -n "$HOME_PHYS" ]; then
		[ "$phys" = "$HOME_PHYS" ] && return 0
		[ "$phys" = "$HOME_PHYS/.config" ] && return 0
		[ "$phys" = "$HOME_PHYS/.local" ] && return 0
		local sub
		for sub in .ssh .gnupg .aws .openclaw .openviking .local/share/keyrings .qwenpaw.secret .config/herdr-core; do
			if [[ "$phys" == "$HOME_PHYS/$sub" || "$phys" == "$HOME_PHYS/$sub/"* ]]; then
				return 0
			fi
		done
		local qw="$HOME_PHYS/.qwenpaw"
		if [[ "$phys" == "$qw" || "$phys" == "$qw/"* ]]; then
			if [ -z "$BILI_PHYS" ] || [[ "$phys" != "$BILI_PHYS" && "$phys" != "$BILI_PHYS/"* ]]; then
				return 0
			fi
		fi
	fi
	if [ -n "$LAUNCHER_DIR" ] && [ "$phys" = "$LAUNCHER_DIR" ] && [ -w "$LAUNCHER_DIR" ]; then
		return 0
	fi
	return 1
}

bwrap_args=(--new-session --die-with-parent --unshare-pid --ro-bind / / --proc /proc --dev /dev --tmpfs /tmp)
declare -A seen_rw=()
ADD_RW_PHYS=""

add_rw() {
	ADD_RW_PHYS=""
	local p="${1:-}"
	[ -n "$p" ] && [ -d "$p" ] || return 0
	local phys
	phys="$(cd -- "$p" 2>/dev/null && pwd -P)" || return 0
	if is_protected_phys "$phys"; then
		return 0
	fi
	if [ -z "${seen_rw[$phys]:-}" ]; then
		seen_rw[$phys]=1
		bwrap_args+=(--bind "$phys" "$phys")
	fi
	ADD_RW_PHYS="$phys"
}

tmpdir="/tmp"
if [ -n "${ALMA_SANDBOX_SCRATCH:-}" ]; then
	add_rw "$ALMA_SANDBOX_SCRATCH"
	if [ -n "$ADD_RW_PHYS" ]; then
		tmpdir="$ADD_RW_PHYS"
	fi
fi
add_rw "$(pwd -P)"
add_rw "$HOME_DIR/Projects"
add_rw "$HOME_DIR/.cache"
add_rw "$HOME_DIR/.qwenpaw/workspaces/default/bilibili"

declare -A seen_ro=()
for d in "$HOME_DIR/.ssh" "$HOME_DIR/.config/gh" "$HOME_DIR/.qwenpaw/workspaces/default/bilibili/agentresearch/.ovkey" "$HOME_DIR/.qwenpaw/workspaces/default/bilibili/.ovkey"; do
	[ -e "$d" ] || continue
	rp="$(/usr/bin/readlink -f -- "$d" 2>/dev/null || true)"
	[ -n "$rp" ] || continue
	if [ -z "${seen_ro[$rp]:-}" ]; then
		seen_ro[$rp]=1
		bwrap_args+=(--ro-bind "$rp" "$rp")
	fi
done

mask_files=(/run/docker.sock /var/run/docker.sock
	"$HOME_DIR/.qwenpaw/workspaces/default/credentials.yaml" "$HOME_DIR/.qwenpaw/workspaces/default/agent.json"
	"$HOME_DIR/.qwenpaw/config.json" "$HOME_DIR/.qwenpaw/nm-bridge.json" "$HOME_DIR/.qwenpaw/credentials.yaml" "$HOME_DIR/.qwenpaw/agent.json")

data_dirs=()
add_data_dir() {
	local d="${1:-}"
	[ -n "$d" ] || return 0
	case "$d" in /*) ;; *) return 0 ;; esac
	d="${d%/}"
	local existing
	for existing in "${data_dirs[@]}"; do
		[ "$existing" = "$d" ] && return 0
	done
	data_dirs+=("$d")
}
add_data_dir "${ALMA_DATA_DIR:-}"
case "${XDG_DATA_HOME:-}" in /*) add_data_dir "$XDG_DATA_HOME/alma" ;; esac
add_data_dir "$HOME_DIR/.local/share/alma"
case "${XDG_CONFIG_HOME:-}" in /*) add_data_dir "$XDG_CONFIG_HOME/alma" ;; esac
add_data_dir "$HOME_DIR/.config/alma"
for d in "${data_dirs[@]}"; do
	mask_files+=("$d/tool-cookies.json" "$d/chat_threads.db" "$d/chat_threads.db-wal" "$d/chat_threads.db-shm")
done

declare -A seen_mf=()
for f in "${mask_files[@]}"; do
	[ -e "$f" ] && [ ! -d "$f" ] || continue
	rp="$(/usr/bin/readlink -f -- "$f" 2>/dev/null || true)"
	[ -n "$rp" ] || continue
	if [ -z "${seen_mf[$rp]:-}" ]; then
		seen_mf[$rp]=1
		bwrap_args+=(--ro-bind /dev/null "$rp")
	fi
done

declare -A seen_md=()
for d in "$HOME_DIR/.gnupg" "$HOME_DIR/.aws" "$HOME_DIR/.openclaw" "$HOME_DIR/.openviking" "$HOME_DIR/.local/share/keyrings" "$HOME_DIR/.qwenpaw.secret"; do
	[ -d "$d" ] || continue
	rp="$(cd -- "$d" 2>/dev/null && pwd -P || true)"
	[ -n "$rp" ] || continue
	if [ -z "${seen_md[$rp]:-}" ]; then
		seen_md[$rp]=1
		bwrap_args+=(--tmpfs "$rp")
	fi
done

INNER_PATH="${PATH:-/usr/bin:/bin}"
for extra_dir in "$HOME_DIR/.local/bin" /home/linuxbrew/.linuxbrew/bin; do
	if [ -d "$extra_dir" ] && [[ ":$INNER_PATH:" != *":$extra_dir:"* ]]; then
		INNER_PATH="$INNER_PATH:$extra_dir"
	fi
done

bwrap_args+=(--clearenv)
if [ -n "$HOME_DIR" ]; then
	bwrap_args+=(--setenv CODEX_HOME "$SANDBOX_CODEX_HOME")
fi
for k in \
	PATH HOME USER LOGNAME SHELL LANG TERM \
	LC_ALL LC_ADDRESS LC_COLLATE LC_CTYPE LC_IDENTIFICATION LC_MEASUREMENT LC_MESSAGES \
	LC_MONETARY LC_NAME LC_NUMERIC LC_PAPER LC_TELEPHONE LC_TIME \
	ALMA_API_URL ALMA_PORT ALMA_DATA_DIR ALMA_BOT_ID ALMA_CHAT_ID ALMA_THREAD_ID \
	ALMA_MESSAGE_ID ALMA_TOOL_CALL_ID ALMA_TURN_TOKEN ALMA_SANDBOX_MODE CI DEBIAN_FRONTEND RTK_DB_PATH; do
	if [ "$k" = "PATH" ]; then val="$INNER_PATH"; else val="${!k:-}"; fi
	if [ -n "$val" ]; then
		bwrap_args+=(--setenv "$k" "$val")
	fi
done
if [ -n "${SSH_AUTH_SOCK:-}" ] && [ -e "$SSH_AUTH_SOCK" ]; then
	bwrap_args+=(--setenv SSH_AUTH_SOCK "$SSH_AUTH_SOCK")
fi
bwrap_args+=(--setenv TMPDIR "$tmpdir")
bwrap_args+=(-- "${shell_args[@]}")

exec /usr/bin/env -i "PATH=/usr/bin:/bin" "HOME=${HOME_DIR:-/}" "$BWRAP" "${bwrap_args[@]}"
