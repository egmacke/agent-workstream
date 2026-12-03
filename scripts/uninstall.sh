#!/usr/bin/env bash
# Remove agent-tracker. Keeps your database and settings unless --purge is given.
set -euo pipefail
PURGE=0; [ "${1:-}" = "--purge" ] && PURGE=1
CFG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/agent-tracker"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/agent-tracker"
UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/agent-tracker.service"
systemctl --user disable --now agent-tracker.service 2>/dev/null || true
rm -f "$UNIT" "$HOME/.local/bin/agent-tracker"
systemctl --user daemon-reload || true
rm -rf "$DATA_DIR/bridge"
if [ "$PURGE" = 1 ]; then
  rm -rf "$DATA_DIR" "$CFG_DIR"
  echo "Removed program, service, database and settings."
else
  echo "Removed program and service. Kept $DATA_DIR (database) and $CFG_DIR (env). Use --purge to delete them."
fi
echo "If you installed Claude hooks, remove them first from Settings → Claude → Remove hooks (or delete the http hooks pointing at /hooks/claude in ~/.claude/settings.json)."
