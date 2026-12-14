#!/usr/bin/env bash
# Installs claude-rotate for the current Linux user. No root needed.
#
#   ./install.sh                  build, install, start the service
#   ./install.sh /path/to/share   the same, and sync with that network share
#
# Safe to run again: it rebuilds, replaces the binary and restarts the service.
set -euo pipefail

cd "$(dirname "$0")"
share="${1:-}"
bin_dir="$HOME/.local/bin"
unit_dir="$HOME/.config/systemd/user"
env_file="$HOME/.config/claude-rotate.env"

command -v go >/dev/null || { echo "Go is not installed or not on PATH. Get it from https://go.dev/dl/" >&2; exit 1; }

claude_path="$(command -v claude || true)"
if [ -z "$claude_path" ]; then
    echo "Warning: the claude command is not on PATH. claude-rotate needs it to read usage." >&2
fi

echo "Building..."
mkdir -p "$bin_dir"
# Build next to the target, then rename: replaces a running binary safely.
go build -o "$bin_dir/.claude-rotate.new" .
mv -f "$bin_dir/.claude-rotate.new" "$bin_dir/claude-rotate"
echo "Installed $bin_dir/claude-rotate"

if [ -n "$share" ]; then
    mkdir -p "$(dirname "$env_file")"
    printf 'CLAUDE_ROTATE_SHARE=%s\n' "$share" > "$env_file"
    chmod 600 "$env_file"
    echo "Share set to $share (in $env_file)"
fi

if ! command -v systemctl >/dev/null || ! systemctl --user show-environment >/dev/null 2>&1; then
    echo
    echo "No systemd user session found, so no service was installed."
    echo "Start it by hand:  $bin_dir/claude-rotate"
    exit 0
fi

mkdir -p "$unit_dir"
unit="$unit_dir/claude-rotate.service"
cp claude-rotate.service "$unit"
# The service has a minimal PATH; make sure it contains the folder claude is in.
if [ -n "$claude_path" ]; then
    claude_dir="$(dirname "$claude_path")"
    case "$claude_dir" in
        "$HOME/.local/bin"|/usr/local/bin|/usr/bin|/bin) ;;
        *) sed -i "s|^Environment=PATH=|Environment=PATH=$claude_dir:|" "$unit" ;;
    esac
fi

systemctl --user daemon-reload
systemctl --user enable claude-rotate >/dev/null 2>&1
systemctl --user restart claude-rotate
sleep 2
if systemctl --user is-active --quiet claude-rotate; then
    echo "Service claude-rotate is running."
else
    echo "Service claude-rotate did not start. See: journalctl --user -u claude-rotate -n 20" >&2
    exit 1
fi

echo
echo "Logs:    journalctl --user -u claude-rotate -f"
echo "Stop:    systemctl --user stop claude-rotate"
if [ -n "$share" ]; then
    echo "If the pool file does not exist on the share yet, create it once:"
    echo "  systemctl --user stop claude-rotate"
    echo "  $bin_dir/claude-rotate -once -share '$share' -share-init"
    echo "  systemctl --user start claude-rotate"
fi
if [ "$(loginctl show-user "$USER" -p Linger --value 2>/dev/null)" != "yes" ]; then
    echo "The service stops when you log out. To keep it running: loginctl enable-linger $USER"
fi
