#!/usr/bin/env bash
set -euo pipefail

# Installs sagax-agent as a standalone SSH host agent on a Linux / Proxmox VE VM.
#
# Required environment variables:
#   BROKER_URL    - https://<broker-host>:8443
#   ENROLL_TOKEN  - agent enrollment token, either:
#                   - Kubernetes ServiceAccount JWT from:
#                     kubectl -n sagax-system create token sagax-agent-enroller --audience sagax-enroll --duration 15m
#                     (also provide CA_FILE or CA_PIN to verify the broker CA)
#                   - or a sagax1 token minted via:
#                     sagax token new --role agent --subject 'pve/*' --ca ca.crt --out tokens.json
#
# Optional environment variables:
#   CA_FILE          - broker CA public certificate path (for K8s JWT enrollment)
#   CA_PIN           - broker CA SHA-256 fingerprint (hex or base64url, alternative to CA_FILE)
#   ENROLL_AUTH_METHOD - auto (default), token, or kubernetes
#   HOST_GROUP       - target group prefix (e.g. "pve" -> "pve/<hostname>")
#   SSH_NODE_NAME    - target node name override (defaults to hostname)
#   SSH_HOST         - IP/hostname to report (defaults to auto-detected outbound IP)
#   SSH_INTERFACE    - network interface name for IP auto-detection
#   SSH_PORT         - SSH port (default: 22)
#   SSH_USERS        - comma-separated allowed SSH principals (default: root)
#   LABELS           - comma-separated key=value labels (e.g. env=lab,hypervisor=pve-1)
#   AGENT_BIN        - path to local sagax-agent binary (default: ./sagax-agent)
#   SSH_USER_CA_PATH - where to write the broker's SSH user CA public key (default: /etc/ssh/sagax_user_ca.pub)

BROKER_URL="${BROKER_URL:-}"
ENROLL_TOKEN="${ENROLL_TOKEN:-}"
ENROLL_AUTH_METHOD="${ENROLL_AUTH_METHOD:-auto}"
CA_FILE="${CA_FILE:-}"
CA_PIN="${CA_PIN:-}"
HOST_GROUP="${HOST_GROUP:-}"
SSH_NODE_NAME="${SSH_NODE_NAME:-}"
SSH_HOST="${SSH_HOST:-}"
SSH_INTERFACE="${SSH_INTERFACE:-}"
SSH_PORT="${SSH_PORT:-22}"
SSH_USERS="${SSH_USERS:-root}"
LABELS="${LABELS:-}"
AGENT_BIN="${AGENT_BIN:-./sagax-agent}"
SSH_USER_CA_PATH="${SSH_USER_CA_PATH:-/etc/ssh/sagax_user_ca.pub}"
INSTALL_DIR="/usr/local/bin"
CONFIG_DIR="/etc/sagax"
STATE_DIR="/var/lib/sagax-agent"
SSHD_DROPIN="/etc/ssh/sshd_config.d/sagax.conf"
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

if [[ $EUID -ne 0 ]]; then
  echo "error: run this script as root" >&2
  exit 1
fi

if [[ -z "$BROKER_URL" ]]; then
  echo "error: BROKER_URL is required" >&2
  exit 1
fi

if [[ ! -f "$STATE_DIR/agent.crt" && -z "$ENROLL_TOKEN" ]]; then
  echo "error: ENROLL_TOKEN is required for initial enrollment" >&2
  exit 1
fi

if [[ ! -x "$AGENT_BIN" ]]; then
  echo "error: sagax-agent binary not found or not executable at $AGENT_BIN (set AGENT_BIN)" >&2
  exit 1
fi

install -m 0755 "$AGENT_BIN" "$INSTALL_DIR/sagax-agent"
install -d -m 0700 "$CONFIG_DIR" "$STATE_DIR"

# Write runtime environment file (token is removed after successful enrollment).
umask 077
cat > "$CONFIG_DIR/agent.env" <<ENVEOF
BROKER_URL=${BROKER_URL}
HOST_GROUP=${HOST_GROUP}
SSH_NODE_NAME=${SSH_NODE_NAME}
SSH_HOST=${SSH_HOST}
SSH_INTERFACE=${SSH_INTERFACE}
SSH_PORT=${SSH_PORT}
SSH_USERS=${SSH_USERS}
LABELS=${LABELS}
ENVEOF
chmod 0600 "$CONFIG_DIR/agent.env"

# Perform initial enrollment + heartbeat so SSH user CA public key is written
# before reloading sshd.
ENROLL_TOKEN="$ENROLL_TOKEN" \
ENROLL_AUTH_METHOD="$ENROLL_AUTH_METHOD" \
CA_FILE="$CA_FILE" \
CA_PIN="$CA_PIN" \
BROKER_URL="$BROKER_URL" \
HOST_GROUP="$HOST_GROUP" \
SSH_NODE_NAME="$SSH_NODE_NAME" \
SSH_HOST="$SSH_HOST" \
SSH_INTERFACE="$SSH_INTERFACE" \
SSH_PORT="$SSH_PORT" \
SSH_USERS="$SSH_USERS" \
LABELS="$LABELS" \
  "$INSTALL_DIR/sagax-agent" \
    --ssh-only \
    --once \
    --identity-dir="$STATE_DIR" \
    --ssh-user-ca-out="$SSH_USER_CA_PATH"

if [[ -f "$SSH_USER_CA_PATH" ]]; then
  install -d -m 0755 /etc/ssh/sshd_config.d
  cat > "$SSHD_DROPIN" <<SSHEOF
# Managed by sagax-agent VM installer.
TrustedUserCAKeys ${SSH_USER_CA_PATH}
SSHEOF
  chmod 0644 "$SSHD_DROPIN"
  sshd -t
  if systemctl is-active --quiet sshd; then
    systemctl reload sshd
  elif systemctl is-active --quiet ssh; then
    systemctl reload ssh
  fi
else
  echo "warning: broker did not return an SSH user CA public key (is --ssh enabled on sagaxd?)" >&2
fi

install -m 0644 "$SCRIPT_DIR/sagax-agent.service" /etc/systemd/system/sagax-agent.service
systemctl daemon-reload
systemctl enable --now sagax-agent.service

echo "sagax-agent installed and running (identity_dir=$STATE_DIR, ssh_user_ca=$SSH_USER_CA_PATH)"
