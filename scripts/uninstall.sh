#!/usr/bin/env bash
# Remove agent-workstream. Keeps your database and settings unless --purge is given.
set -euo pipefail
PURGE=0; [ "${1:-}" = "--purge" ] && PURGE=1
CFG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/agent-workstream"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/agent-workstream"
UNIT="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/agent-workstream.service"
systemctl --user disable --now agent-workstream.service 2>/dev/null || true
rm -f "$UNIT" "$HOME/.local/bin/agent-workstream"
# Links left behind when an agent-tracker install was moved to the new name.
for l in "$HOME/.local/bin/agent-tracker" "${XDG_CONFIG_HOME:-$HOME/.config}/agent-tracker" "${XDG_DATA_HOME:-$HOME/.local/share}/agent-tracker" "${XDG_STATE_HOME:-$HOME/.local/state}/agent-tracker"; do
  [ -L "$l" ] && rm -f "$l"
done
systemctl --user daemon-reload || true
rm -rf "$DATA_DIR/bridge"
if [ "$PURGE" = 1 ]; then
  rm -rf "$DATA_DIR" "$CFG_DIR"
  echo "Removed program, service, database and settings."
else
  echo "Removed program and service. Kept $DATA_DIR (database) and $CFG_DIR (env). Use --purge to delete them."
fi
echo "If you installed Claude hooks, remove them first from Settings → Claude → Remove hooks (or delete the http hooks pointing at /hooks/claude in ~/.claude/settings.json)."
