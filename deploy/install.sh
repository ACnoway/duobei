#!/usr/bin/env bash
# Duobei native Linux installer & safe uninstaller.
# Uninstall preserves backup repositories and state data by default.
set -euo pipefail

ACTION="${1:-install}"
BIN_SRC="${2:-./bin/duobei}"

require_root() {
  if [ "$(id -u)" -ne 0 ]; then
    echo "Please run as root (sudo)." >&2
    exit 1
  fi
}

install_duobei() {
  require_root
  if [ ! -x "${BIN_SRC}" ]; then
    echo "Binary not found or not executable: ${BIN_SRC}" >&2
    exit 1
  fi

  id -u duobei >/dev/null 2>&1 || useradd --system --home-dir /var/lib/duobei --shell /usr/sbin/nologin duobei
  id -u duobei-agent >/dev/null 2>&1 || useradd --system --home-dir /var/lib/duobei/agent --shell /usr/sbin/nologin duobei-agent

  install -d -m 0750 -o duobei -g duobei /etc/duobei /var/lib/duobei/server /var/lib/duobei/repos /var/lib/duobei/restores
  install -d -m 0750 -o duobei -g duobei /var/lib/duobei/agent /var/lib/duobei/agent/work

  install -m 0755 "${BIN_SRC}" /usr/local/bin/duobei
  install -m 0644 deploy/systemd/duobei-server.service /etc/systemd/system/duobei-server.service
  install -m 0644 deploy/systemd/duobei-agent.service /etc/systemd/system/duobei-agent.service

  if [ ! -f /etc/duobei/server.env ]; then
    cat > /etc/duobei/server.env <<'EOF'
DUOBEI_LISTEN=127.0.0.1:8090
DUOBEI_ALLOWED_SOURCES=/srv,/var/www
DUOBEI_ALLOWED_REPOS=/var/lib/duobei/repos
DUOBEI_ALLOWED_RESTORES=/var/lib/duobei/restores
# Set DUOBEI_ENABLE_DOCKER=true only if host Docker maintenance stop/start is required
DUOBEI_ENABLE_DOCKER=false
# Custom shell scripts are disabled by default
DUOBEI_ENABLE_SCRIPTS=false
EOF
    chmod 0640 /etc/duobei/server.env
    chown root:duobei /etc/duobei/server.env
  fi

  systemctl daemon-reload
  systemctl enable --now duobei-server.service
  echo "Duobei installed and started. Check setup token with:"
  echo "  journalctl -u duobei-server -n 30 --no-pager"
}

uninstall_duobei() {
  require_root
  systemctl disable --now duobei-server.service duobei-agent.service 2>/dev/null || true
  rm -f /etc/systemd/system/duobei-server.service /etc/systemd/system/duobei-agent.service
  rm -f /usr/local/bin/duobei
  systemctl daemon-reload
  echo "Duobei binaries and systemd units removed."
  echo "Backup data and config in /var/lib/duobei and /etc/duobei were PRESERVED."
}

case "${ACTION}" in
  install) install_duobei ;;
  uninstall) uninstall_duobei ;;
  *) echo "Usage: $0 [install <binary>|uninstall]" >&2; exit 2 ;;
esac
