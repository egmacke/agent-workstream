#!/usr/bin/env bash
# Install or update agent-tracker for the current user.
#   ./scripts/install.sh            build, install, enable and start the user service
#   ./scripts/install.sh --demo     also add demo workspaces (fixture data, no credentials)
#   ./scripts/install.sh --no-start install files only
#   ./scripts/install.sh --no-boot  start at login instead of at boot (no linger)
#   ./scripts/install.sh --no-lan   serve the UI on loopback only (no HTTPS network listener)
set -euo pipefail
cd "$(dirname "$0")/.."
DEMO=0; START=1; BOOT=1; LAN=1
for a in "$@"; do
  case "$a" in
    --demo) DEMO=1 ;;
    --no-start) START=0 ;;
    --no-boot) BOOT=0 ;;
    --no-lan) LAN=0 ;;
    *) echo "unknown option $a" >&2; exit 2 ;;
  esac
done
BIN_DIR="$HOME/.local/bin"
CFG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/agent-tracker"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/agent-tracker"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
mkdir -p "$BIN_DIR" "$CFG_DIR" "$DATA_DIR" "$UNIT_DIR"
chmod 700 "$CFG_DIR" "$DATA_DIR"

echo "==> Building"
command -v go >/dev/null || { echo "Go 1.23+ is required to build (https://go.dev/dl/)" >&2; exit 1; }
VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$BIN_DIR/agent-tracker.new" ./cmd/agent-tracker
mv "$BIN_DIR/agent-tracker.new" "$BIN_DIR/agent-tracker"

NODE="$(command -v node || true)"
[ -z "$NODE" ] && [ -x "$HOME/.volta/bin/node" ] && NODE="$HOME/.volta/bin/node"
CLAUDE="$(command -v claude || true)"
[ -z "$CLAUDE" ] && [ -x "$HOME/.local/bin/claude" ] && CLAUDE="$HOME/.local/bin/claude"
GH="$(command -v gh || true)"

echo "==> Installing Agent SDK bridge"
rm -rf "$DATA_DIR/bridge.new"
mkdir -p "$DATA_DIR/bridge.new"
cp bridge/bridge.mjs bridge/package.json "$DATA_DIR/bridge.new/"
[ -f bridge/package-lock.json ] && cp bridge/package-lock.json "$DATA_DIR/bridge.new/"
if [ -n "$NODE" ]; then
  NPM="$(dirname "$NODE")/npm"; [ -x "$NPM" ] || NPM="$(command -v npm || true)"
  if [ -n "$NPM" ]; then
    (cd "$DATA_DIR/bridge.new" && "$NPM" ci --omit=optional --no-audit --no-fund --loglevel=error 2>/dev/null || "$NPM" install --omit=optional --no-audit --no-fund --loglevel=error)
    rm -rf "$DATA_DIR/bridge"; mv "$DATA_DIR/bridge.new" "$DATA_DIR/bridge"
  else
    echo "    npm not found: dashboard control of Claude sessions will be unavailable (discovery still works)"
  fi
else
  echo "    node not found: dashboard control of Claude sessions will be unavailable (discovery still works)"
fi
cp README.md "$DATA_DIR/README.md" 2>/dev/null || true

ENV_FILE="$CFG_DIR/env"
if [ ! -f "$ENV_FILE" ]; then
  echo "==> Writing $ENV_FILE"
  P="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
  for b in "$NODE" "$CLAUDE" "$GH"; do [ -n "$b" ] && P="$(dirname "$b"):$P"; done
  {
    echo "# agent-tracker service environment (read by systemd and install.sh)"
    echo "AGENT_TRACKER_ADDR=127.0.0.1:7788"
    echo "PATH=$P"
    [ -n "$NODE" ] && echo "AGENT_TRACKER_NODE=$NODE"
    [ -n "$CLAUDE" ] && echo "AGENT_TRACKER_CLAUDE=$CLAUDE"
    echo "AGENT_TRACKER_DEMO=$DEMO"
    echo "# Where provider credentials are kept: file (encrypted in the database, key in"
    echo "# ~/.config/agent-tracker/secret.key), keyring (desktop keyring) or auto. The"
    echo "# service starts at boot, before the desktop keyring is unlocked, so file is the default."
    echo "AGENT_TRACKER_SECRETS=file"
    echo "# Accept other agent-tracker instances (mutual TLS, only fingerprints you allow):"
    echo "#AGENT_TRACKER_PEER_LISTEN=0.0.0.0:7790"
    echo "# ssh-agent for SSH environments (or use a dedicated, restricted key):"
    echo "#SSH_AUTH_SOCK=/run/user/$(id -u)/ssh-agent.socket"
  } > "$ENV_FILE"
  chmod 600 "$ENV_FILE"
fi
# Starting before login means the desktop keyring is locked when the service starts.
if [ "$BOOT" = 1 ] && ! grep -q '^AGENT_TRACKER_SECRETS=' "$ENV_FILE"; then
  echo "AGENT_TRACKER_SECRETS=file" >> "$ENV_FILE"
fi
# Network access (HTTPS + password login); kept in step with --no-lan on re-install.
if [ "$LAN" = 1 ] && ! grep -q '^#\?AGENT_TRACKER_LAN_LISTEN=' "$ENV_FILE"; then
  { echo "# Serve the dashboard to other devices over HTTPS, after a password login (agent-tracker web-password):"
    echo "AGENT_TRACKER_LAN_LISTEN=0.0.0.0:7443"; } >> "$ENV_FILE"
elif [ "$LAN" = 0 ]; then
  sed -i 's/^AGENT_TRACKER_LAN_LISTEN=/#AGENT_TRACKER_LAN_LISTEN=/' "$ENV_FILE"
fi
if [ "$DEMO" = 1 ]; then
  sed -i 's/^AGENT_TRACKER_DEMO=.*/AGENT_TRACKER_DEMO=1/' "$ENV_FILE"; grep -q '^AGENT_TRACKER_DEMO=' "$ENV_FILE" || echo "AGENT_TRACKER_DEMO=1" >> "$ENV_FILE"
fi

echo "==> Installing systemd user unit"
cp deploy/agent-tracker.service "$UNIT_DIR/agent-tracker.service"
systemctl --user daemon-reload

echo "==> Checking dependencies as the service sees them (non-interactive)"
systemd-run --user --wait --pipe --quiet -p EnvironmentFile="$ENV_FILE" "$BIN_DIR/agent-tracker" doctor || echo "    (doctor reported problems; see above)"

if grep -q '^AGENT_TRACKER_LAN_LISTEN=' "$ENV_FILE"; then
  if [ -t 0 ] && ! "$BIN_DIR/agent-tracker" web-password --check 2>/dev/null; then
    echo "==> Set the password for network access to the dashboard"
    "$BIN_DIR/agent-tracker" web-password || echo "    (skipped: set it later with agent-tracker web-password)"
  fi
fi

if [ "$BOOT" = 1 ]; then
  echo "==> Starting at boot (before login): enabling linger for $USER"
  loginctl enable-linger "$USER" || echo "    could not enable linger; the service will start at login instead"
fi

if [ "$START" = 1 ]; then
  systemctl --user enable agent-tracker.service >/dev/null
  systemctl --user restart agent-tracker.service
  ADDR="$(sed -n 's/^AGENT_TRACKER_ADDR=//p' "$ENV_FILE")"
  for _ in $(seq 1 20); do curl -fsS "http://${ADDR:-127.0.0.1:7788}/healthz" >/dev/null 2>&1 && break; sleep 0.5; done
  echo "==> Running: http://${ADDR:-127.0.0.1:7788}/"
  echo "    Logs:    journalctl --user -u agent-tracker -f"
  if [ "$BOOT" = 1 ]; then echo "    Starts at boot."; else echo "    Starts at login. To start at boot: loginctl enable-linger \"$USER\""; fi
  if grep -q '^AGENT_TRACKER_LAN_LISTEN=' "$ENV_FILE"; then
    PORT="$(sed -n 's/^AGENT_TRACKER_LAN_LISTEN=.*://p' "$ENV_FILE")"
    echo "    Network: https://$(hostname):${PORT:-7443}/ (self-signed certificate; fingerprint in the log and Settings → Network access)"
  fi
  echo "    Credentials: open the dashboard (a setup dialog appears) or run: agent-tracker setup"
fi
