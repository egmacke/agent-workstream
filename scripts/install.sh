#!/usr/bin/env bash
# Install or update agent-workstream for the current user.
#   ./scripts/install.sh            build, install, enable and start the user service
#   ./scripts/install.sh --demo     also add demo workspaces (fixture data, no credentials)
#   ./scripts/install.sh --no-start install files only
#   ./scripts/install.sh --no-boot  start at login instead of at boot (no linger)
#   ./scripts/install.sh --no-lan   serve the UI on loopback only (default: also to the network, HTTPS + sign-in)
#   ./scripts/install.sh --lan      serve the UI to the network too (the default on a first install)
#   ./scripts/install.sh --peer     accept other instances on 0.0.0.0:7790 and advertise on the local network
#                                   (mutual TLS; pairing needs a PIN shown here; the default on a first install)
#   ./scripts/install.sh --no-peer  turn the peer listener off
#   ./scripts/install.sh --no-dist  skip the builds for other platforms (copied to SSH hosts that need them)
#   ./scripts/install.sh --upgrade  non-interactive reinstall over an existing install (used by agent-workstream upgrade)
#
# Run from a source checkout it builds with Go. Run from an unpacked release
# archive (see install.sh at the repository root) it installs the prebuilt
# binary instead; builds for SSH hosts are then downloaded from the release
# when a host needs one. Re-running keeps your network setting unless you pass
# --lan or --no-lan, and your peer setting unless you pass --peer or --no-peer.
set -euo pipefail
cd "$(dirname "$0")/.."
DEMO=0; START=1; BOOT=1; LAN=; PEER=; DIST=1; UPGRADE=0
PREBUILT=0; [ -f ./agent-workstream ] && [ ! -f go.mod ] && PREBUILT=1
for a in "$@"; do
  case "$a" in
    --demo) DEMO=1 ;;
    --no-start) START=0 ;;
    --no-boot) BOOT=0 ;;
    --lan) LAN=1 ;;
    --no-lan) LAN=0 ;;
    --peer) PEER=1 ;;
    --no-peer) PEER=0 ;;
    --no-dist) DIST=0 ;;
    --upgrade) UPGRADE=1 ;;
    *) echo "unknown option $a" >&2; exit 2 ;;
  esac
done
BIN_DIR="$HOME/.local/bin"

# This project was called agent-tracker. Stop that service and move its
# settings, data and state across before anything is created under the new
# name; a symlink is left at each old path.
if [ -f "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/agent-tracker.service" ]; then
  echo "==> Replacing the agent-tracker service with agent-workstream"
  systemctl --user disable --now agent-tracker.service 2>/dev/null || true
  rm -f "${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user/agent-tracker.service"
  systemctl --user daemon-reload || true
fi
for base in "${XDG_CONFIG_HOME:-$HOME/.config}" "${XDG_DATA_HOME:-$HOME/.local/share}" "${XDG_STATE_HOME:-$HOME/.local/state}"; do
  if [ -d "$base/agent-tracker" ] && [ ! -L "$base/agent-tracker" ] && [ ! -e "$base/agent-workstream" ]; then
    mv "$base/agent-tracker" "$base/agent-workstream" && ln -s "$base/agent-workstream" "$base/agent-tracker"
    echo "==> Moved $base/agent-tracker to $base/agent-workstream"
  fi
done
OLD_ENV="${XDG_CONFIG_HOME:-$HOME/.config}/agent-workstream/env"
[ -f "$OLD_ENV" ] && sed -i 's/AGENT_TRACKER_/AGENT_WORKSTREAM_/g; s/agent-tracker/agent-workstream/g' "$OLD_ENV"
CFG_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/agent-workstream"
DATA_DIR="${XDG_DATA_HOME:-$HOME/.local/share}/agent-workstream"
UNIT_DIR="${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user"
mkdir -p "$BIN_DIR" "$CFG_DIR" "$DATA_DIR" "$UNIT_DIR"
chmod 700 "$CFG_DIR" "$DATA_DIR"

if [ "$PREBUILT" = 1 ]; then
  echo "==> Installing agent-workstream $(./agent-workstream version)"
  cp ./agent-workstream "$BIN_DIR/agent-workstream.new"
  chmod 0755 "$BIN_DIR/agent-workstream.new"
  mv "$BIN_DIR/agent-workstream.new" "$BIN_DIR/agent-workstream"
  # Builds for SSH hosts come from the release now; drop any left by an
  # earlier install so a host never gets an older version.
  rm -rf "$DATA_DIR/dist"
else
  echo "==> Building"
  command -v go >/dev/null || { echo "Go 1.23+ is required to build (https://go.dev/dl/)" >&2; exit 1; }
  VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$BIN_DIR/agent-workstream.new" ./cmd/agent-workstream
  mv "$BIN_DIR/agent-workstream.new" "$BIN_DIR/agent-workstream"

  if [ "$DIST" = 1 ]; then
    # The dashboard installs and updates agent-workstream on SSH hosts by itself;
    # these builds serve hosts whose OS or architecture differs from this one.
    echo "==> Building for other platforms (SSH hosts)"
    mkdir -p "$DATA_DIR/dist"
    SELF="$(go env GOOS)/$(go env GOARCH)"
    for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
      [ "$t" = "$SELF" ] && continue
      out="$DATA_DIR/dist/agent-workstream-${t%/*}-${t#*/}"
      if GOOS="${t%/*}" GOARCH="${t#*/}" CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$out.new" ./cmd/agent-workstream; then
        mv "$out.new" "$out"
      else
        echo "    $t: build failed (hosts on $t need agent-workstream remote setup --binary)"
      fi
    done
  fi
fi

NODE="$(command -v node || true)"
[ -z "$NODE" ] && [ -x "$HOME/.volta/bin/node" ] && NODE="$HOME/.volta/bin/node"
CLAUDE="$(command -v claude || true)"
[ -z "$CLAUDE" ] && [ -x "$HOME/.local/bin/claude" ] && CLAUDE="$HOME/.local/bin/claude"
GH="$(command -v gh || true)"
STK="$(command -v stk || true)"

echo "==> Installing Agent SDK bridge"
rm -rf "$DATA_DIR/bridge.new"
mkdir -p "$DATA_DIR/bridge.new"
cp bridge/bridge.mjs bridge/package.json "$DATA_DIR/bridge.new/"
[ -f bridge/package-lock.json ] && cp bridge/package-lock.json "$DATA_DIR/bridge.new/"
if [ -n "$NODE" ]; then
  NPM="$(dirname "$NODE")/npm"; [ -x "$NPM" ] || NPM="$(command -v npm || true)"
  if [ -n "$NPM" ]; then
    (
      cd "$DATA_DIR/bridge.new"
      if ! "$NPM" ci --omit=optional --no-audit --no-fund --loglevel=error 2>/dev/null; then
        "$NPM" install --omit=optional --no-audit --no-fund --loglevel=error
      fi
    )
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
  [ -z "$LAN" ] && LAN=1
  [ -z "$PEER" ] && PEER=1
  echo "==> Writing $ENV_FILE"
  P="$HOME/.local/bin:/usr/local/bin:/usr/bin:/bin"
  for b in "$NODE" "$CLAUDE" "$GH" "$STK"; do [ -n "$b" ] && P="$(dirname "$b"):$P"; done
  {
    echo "# agent-workstream service environment (read by systemd and install.sh)"
    echo "# 0.0.0.0:7788 also serves other devices: HTTPS with a password sign-in (agent-workstream"
    echo "# web-password); this machine keeps http://127.0.0.1:7788. 127.0.0.1:7788 = this machine only."
    echo "AGENT_WORKSTREAM_ADDR=127.0.0.1:7788"
    echo "PATH=$P"
    [ -n "$NODE" ] && echo "AGENT_WORKSTREAM_NODE=$NODE"
    [ -n "$CLAUDE" ] && echo "AGENT_WORKSTREAM_CLAUDE=$CLAUDE"
    echo "AGENT_WORKSTREAM_DEMO=$DEMO"
    echo "# Where provider credentials are kept: file (encrypted in the database, key in"
    echo "# ~/.config/agent-workstream/secret.key), keyring (desktop keyring) or auto. The"
    echo "# service starts at boot, before the desktop keyring is unlocked, so file is the default."
    echo "AGENT_WORKSTREAM_SECRETS=file"
    echo "# Accept other agent-workstream instances (mutual TLS, only fingerprints you allow or pair"
    echo "# with a PIN) and advertise this one on the local network (mDNS). Comment out to turn off."
    echo "#AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790"
    echo "# ssh-agent for SSH environments (or use a dedicated, restricted key):"
    echo "#SSH_AUTH_SOCK=/run/user/$(id -u)/ssh-agent.socket"
  } > "$ENV_FILE"
  chmod 600 "$ENV_FILE"
fi
# Agents and the dashboard use stk for branches and stacks when it is installed.
if [ -n "$STK" ] && ! grep -q "^PATH=\(.*:\)\?$(dirname "$STK")\(:\|$\)" "$ENV_FILE"; then
  sed -i "s#^PATH=#PATH=$(dirname "$STK"):#" "$ENV_FILE"
  echo "==> Added $(dirname "$STK") to the service PATH (stk)"
fi
# Starting before login means the desktop keyring is locked when the service starts.
if [ "$BOOT" = 1 ] && ! grep -q '^AGENT_WORKSTREAM_SECRETS=' "$ENV_FILE"; then
  echo "AGENT_WORKSTREAM_SECRETS=file" >> "$ENV_FILE"
fi
# Network access (HTTPS + password sign-in on the same port); kept in step with --no-lan.
PORT="$(sed -n 's/^AGENT_WORKSTREAM_ADDR=.*://p' "$ENV_FILE")"; PORT="${PORT:-7788}"
if [ -z "$LAN" ]; then
  case "$(sed -n 's/^AGENT_WORKSTREAM_ADDR=//p' "$ENV_FILE")" in 127.*|localhost:*|\[::1\]:*) LAN=0 ;; *) LAN=1 ;; esac
elif [ "$LAN" = 1 ]; then
  sed -i "s/^AGENT_WORKSTREAM_ADDR=127\.0\.0\.1:/AGENT_WORKSTREAM_ADDR=0.0.0.0:/" "$ENV_FILE"
else
  sed -i "s/^AGENT_WORKSTREAM_ADDR=0\.0\.0\.0:/AGENT_WORKSTREAM_ADDR=127.0.0.1:/" "$ENV_FILE"
fi
sed -i 's/^AGENT_WORKSTREAM_LAN_LISTEN=/#AGENT_WORKSTREAM_LAN_LISTEN=/' "$ENV_FILE"
# Peer listener (other instances, pairing, local network discovery); kept unless --peer or --no-peer.
if [ "$PEER" = 1 ] && ! grep -q '^AGENT_WORKSTREAM_PEER_LISTEN=' "$ENV_FILE"; then
  if grep -q '^#AGENT_WORKSTREAM_PEER_LISTEN=' "$ENV_FILE"; then
    sed -i 's/^#AGENT_WORKSTREAM_PEER_LISTEN=/AGENT_WORKSTREAM_PEER_LISTEN=/' "$ENV_FILE"
  else
    echo "AGENT_WORKSTREAM_PEER_LISTEN=0.0.0.0:7790" >> "$ENV_FILE"
  fi
elif [ "$PEER" = 0 ]; then
  sed -i 's/^AGENT_WORKSTREAM_PEER_LISTEN=/#AGENT_WORKSTREAM_PEER_LISTEN=/' "$ENV_FILE"
fi
if [ "$DEMO" = 1 ]; then
  sed -i 's/^AGENT_WORKSTREAM_DEMO=.*/AGENT_WORKSTREAM_DEMO=1/' "$ENV_FILE"; grep -q '^AGENT_WORKSTREAM_DEMO=' "$ENV_FILE" || echo "AGENT_WORKSTREAM_DEMO=1" >> "$ENV_FILE"
fi

# Commands and Claude Code settings written before the rename call
# agent-tracker; keep that name working.
if [ -e "$BIN_DIR/agent-tracker" ] || [ -L "$BIN_DIR/agent-tracker" ]; then
  ln -sfn agent-workstream "$BIN_DIR/agent-tracker"
fi

echo "==> Installing systemd user unit"
cp deploy/agent-workstream.service "$UNIT_DIR/agent-workstream.service"
systemctl --user daemon-reload

echo "==> Checking dependencies as the service sees them (non-interactive)"
systemd-run --user --wait --pipe --quiet -p EnvironmentFile="$ENV_FILE" "$BIN_DIR/agent-workstream" doctor || echo "    (doctor reported problems; see above)"

if [ "$LAN" = 1 ] && [ "$UPGRADE" = 0 ]; then
  if [ -t 0 ] && ! "$BIN_DIR/agent-workstream" web-password --check 2>/dev/null; then
    echo "==> Set the password for network access to the dashboard"
    "$BIN_DIR/agent-workstream" web-password || echo "    (skipped: set it later with agent-workstream web-password)"
  fi
fi

if [ "$BOOT" = 1 ]; then
  echo "==> Starting at boot (before login): enabling linger for $USER"
  loginctl enable-linger "$USER" || echo "    could not enable linger; the service will start at login instead"
fi

if [ "$START" = 1 ]; then
  systemctl --user enable agent-workstream.service >/dev/null
  systemctl --user restart agent-workstream.service
  for _ in $(seq 1 20); do curl -fsS "http://127.0.0.1:$PORT/healthz" >/dev/null 2>&1 && break; sleep 0.5; done
  echo "==> Running: http://127.0.0.1:$PORT/"
  echo "    Logs:    journalctl --user -u agent-workstream -f"
  if [ "$BOOT" = 1 ]; then echo "    Starts at boot."; else echo "    Starts at login. To start at boot: loginctl enable-linger \"$USER\""; fi
  if [ "$LAN" = 1 ]; then
    echo "    Network: https://$(hostname):$PORT/ (password sign-in; self-signed certificate, fingerprint in Settings → Network access)"
  fi
  if grep -q '^AGENT_WORKSTREAM_PEER_LISTEN=' "$ENV_FILE"; then
    echo "    Peers:   $(sed -n 's/^AGENT_WORKSTREAM_PEER_LISTEN=//p' "$ENV_FILE") (pair other instances in Settings → Remote, or: agent-workstream peer pairing)"
  fi
  echo "    Credentials: open the dashboard (a setup dialog appears) or run: agent-workstream setup"
fi
