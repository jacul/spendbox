#!/usr/bin/env bash
set -euo pipefail

# SpendBox Installer for Ubuntu/Debian Linux
# Usage (public repo — no GitHub token required):
#   SPENDBOX_GITHUB_REPO="owner/spendbox" sudo -E bash install.sh [v0.1.0]
# Optional for private repos:
#   SPENDBOX_GITHUB_TOKEN="github_pat_..."

REPO="${SPENDBOX_GITHUB_REPO:-}"
TOKEN="${SPENDBOX_GITHUB_TOKEN:-}"
VERSION="${1:-latest}"
ARCH="$(uname -m)"

case "$ARCH" in
  x86_64) GOARCH="amd64" ;;
  aarch64|arm64) GOARCH="arm64" ;;
  *) echo "Unsupported architecture: $ARCH" >&2; exit 1 ;;
esac

if [[ -z "$REPO" ]]; then
  echo "Error: set SPENDBOX_GITHUB_REPO='owner/repo' before running install.sh" >&2
  exit 1
fi

AUTH_HEADER=()
if [[ -n "$TOKEN" ]]; then
  AUTH_HEADER=(-H "Authorization: Bearer ${TOKEN}")
fi

echo "==> Installing system dependencies (poppler-utils, rclone, curl, jq, openssl, python3)..."
apt-get update -qq
apt-get install -y -qq poppler-utils rclone curl jq tar ca-certificates openssl util-linux python3

if [[ "$VERSION" == "latest" ]]; then
  API_URL="https://api.github.com/repos/${REPO}/releases/latest"
else
  API_URL="https://api.github.com/repos/${REPO}/releases/tags/${VERSION}"
fi

echo "==> Fetching release metadata from ${API_URL}..."
REL_JSON="$(curl -fsSL -H "Accept: application/vnd.github+json" "${AUTH_HEADER[@]}" "$API_URL")"
TAG="$(echo "$REL_JSON" | jq -r '.tag_name')"
VER_NUM="${TAG#v}"
ASSET="spendbox_${VER_NUM}_linux_${GOARCH}.tar.gz"

TAR_URL="$(echo "$REL_JSON" | jq -r --arg name "$ASSET" '.assets[] | select(.name == $name) | .url')"
SUMS_URL="$(echo "$REL_JSON" | jq -r '.assets[] | select(.name == "SHA256SUMS") | .url')"

if [[ -z "$TAR_URL" || -z "$SUMS_URL" ]]; then
  echo "Error: release ${TAG} is missing ${ASSET} or SHA256SUMS" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
trap 'rm -rf "$TMP_DIR"' EXIT

echo "==> Downloading ${ASSET} and SHA256SUMS..."
curl -fsSL -H "Accept: application/octet-stream" "${AUTH_HEADER[@]}" "$TAR_URL" -o "${TMP_DIR}/${ASSET}"
curl -fsSL -H "Accept: application/octet-stream" "${AUTH_HEADER[@]}" "$SUMS_URL" -o "${TMP_DIR}/SHA256SUMS"

echo "==> Verifying SHA256 checksum..."
(cd "$TMP_DIR" && grep " ${ASSET}\$" SHA256SUMS | sha256sum -c -)

echo "==> Creating dedicated unprivileged user 'spendbox' and directories..."
id -u spendbox >/dev/null 2>&1 || useradd --system --home-dir /data/finance --shell /usr/sbin/nologin spendbox
mkdir -p /etc/spendbox /var/lib/spendbox /usr/local/lib/spendbox \
  /data/finance/sync/{Inbox,NeedsReview,Archive} \
  /data/finance/{config,parsed,state,raw,backups}
chown -R spendbox:spendbox /data/finance /var/lib/spendbox
chmod 0700 /var/lib/spendbox

echo "==> Installing /usr/local/bin/spendbox (root:root 0755)..."
tar -xzf "${TMP_DIR}/${ASSET}" -C "$TMP_DIR"
install -o root -g root -m 0755 "${TMP_DIR}/spendbox" /usr/local/bin/spendbox

if [[ ! -f /etc/spendbox/config.yaml ]]; then
  cat > /etc/spendbox/config.yaml <<EOF
listen_addr: "0.0.0.0:8766"
data_dir: "/data/finance"
sync_dir: "/data/finance/sync"
auto_file: true
scan_interval_sec: 30
stable_wait_sec: 5
max_backups: 10
pdftotext_bin: "/usr/bin/pdftotext"
update:
  github_repo: "${REPO}"
  token_env: "SPENDBOX_GITHUB_TOKEN"
  check_interval_m: 240
  binary_path: "/usr/local/bin/spendbox"
  service_name: "spendbox.service"
  health_url: "http://127.0.0.1:8766/healthz"
EOF
  chmod 0640 /etc/spendbox/config.yaml
  chown root:spendbox /etc/spendbox/config.yaml
fi

GENERATED_PW=""
if [[ ! -f /etc/spendbox/env ]]; then
  GENERATED_PW="$(openssl rand -base64 18 | tr -dc 'A-Za-z0-9' | head -c 16)"
  AUTH_HASH="$(printf '%s\n' "$GENERATED_PW" | /usr/local/bin/spendbox hash-password -stdin)"
  INTERNAL_TOK="$(openssl rand -hex 24)"
  cat > /etc/spendbox/env <<EOF
SPENDBOX_AUTH_HASH=${AUTH_HASH}
SPENDBOX_INTERNAL_TOKEN=${INTERNAL_TOK}
SPENDBOX_RCLONE_REMOTE=gdrive:
SPENDBOX_RCLONE_CONF=/var/lib/spendbox/rclone.conf
SPENDBOX_GITHUB_TOKEN=${TOKEN}
EOF
  chmod 0640 /etc/spendbox/env
  chown root:spendbox /etc/spendbox/env
fi

if [[ -d "${TMP_DIR}/deploy" ]]; then
  install -o root -g root -m 0755 "${TMP_DIR}/deploy/spendbox-sync.sh" /usr/local/lib/spendbox/sync.sh
  install -o root -g root -m 0755 "${TMP_DIR}/deploy/spendbox_drive_sync.py" /usr/local/lib/spendbox/drive_sync.py
  install -m 0644 "${TMP_DIR}/deploy/spendbox.service" /etc/systemd/system/spendbox.service
  install -m 0644 "${TMP_DIR}/deploy/spendbox-updater.path" /etc/systemd/system/spendbox-updater.path
  install -m 0644 "${TMP_DIR}/deploy/spendbox-updater.service" /etc/systemd/system/spendbox-updater.service
  install -m 0644 "${TMP_DIR}/deploy/spendbox-sync.service" /etc/systemd/system/spendbox-sync.service
  install -m 0644 "${TMP_DIR}/deploy/spendbox-sync.timer" /etc/systemd/system/spendbox-sync.timer
  systemctl daemon-reload
  systemctl enable --now spendbox.service spendbox-updater.path
fi

echo "==> SpendBox ${TAG} installed!"
echo "    Web UI:      http://$(hostname -I | awk '{print $1}'):8766"
if [[ -n "$GENERATED_PW" ]]; then
  echo "    Web UI Pass: ${GENERATED_PW}  (change anytime via 'spendbox hash-password' -> /etc/spendbox/env)"
fi
echo "    Config:      /etc/spendbox/config.yaml"
echo "    Accounts:    /data/finance/config/accounts.yaml"
echo "    Next step:   Save rclone config to /var/lib/spendbox/rclone.conf (chown spendbox:spendbox, chmod 600), add .rclone-check sentinels, and enable spendbox-sync.timer"
